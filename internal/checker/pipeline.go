package checker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Kuronatu/BoothChecker/internal/archive"
	"github.com/Kuronatu/BoothChecker/internal/booth"
	"github.com/Kuronatu/BoothChecker/internal/db"
	"github.com/Kuronatu/BoothChecker/internal/diff"
	"github.com/Kuronatu/BoothChecker/internal/discord"
	"github.com/Kuronatu/BoothChecker/internal/logging"
	"github.com/Kuronatu/BoothChecker/internal/storage"
	"github.com/Kuronatu/BoothChecker/internal/summary"
)

const (
	ChangelogMaxAttempts = 3
	ChangelogFailedNote  = "⚠️ 파일 분석에 실패해 변경 내역 없이 알립니다."
	PlaceholderThumbURL  = "https://asset.booth.pm/assets/thumbnail_placeholder_f_150x150-73e650fbec3b150090cbda36377f1a3402c01e36fa067d01.png"
)

type ItemStore interface {
	GetBoothItems(ctx context.Context) ([]db.CheckerItem, error)
}

type BoothClient interface {
	Crawling(ctx context.Context, orderNum string, productOnly []string, sessionCookie string) (*booth.CrawlResult, error)
	CrawlingGift(ctx context.Context, orderNum string, sessionCookie string) (*booth.CrawlResult, error)
	DownloadItem(ctx context.Context, downloadNumber, filepath, sessionCookie string) error
	CrawlingProduct(ctx context.Context, productURL string) *booth.AuthorInfo
}

type Notifier interface {
	SendUpdateMessage(ctx context.Context, msg discord.UpdateMessage) discord.DeliveryOutcome
	SendChangelogFile(ctx context.Context, channelID int64, filePath string) error
	SendErrorMessage(ctx context.Context, channelID, userID int64) error
	ResetErrorCount(userID int64)
}

type Options struct {
	BaseDir              string // defaults to "."
	RefreshInterval      time.Duration
	ArchiveRetentionDays int
	MaxWorkers           int
	DryRun               bool
	S3Configured         bool
}

type changelogFailureState struct {
	downloadSetKey string
	count          int
}

type Pipeline struct {
	store      ItemStore
	booth      BoothClient
	notifier   Notifier
	summarizer summary.Summarizer
	uploader   storage.Uploader
	logger     *slog.Logger
	opts       Options

	resetMu    sync.Mutex
	resetUsers map[int64]struct{}

	failMu            sync.Mutex
	changelogFailures map[string]changelogFailureState
}

func NewPipeline(
	store ItemStore,
	boothClient BoothClient,
	notifier Notifier,
	summarizer summary.Summarizer,
	uploader storage.Uploader,
	logger *slog.Logger,
	opts Options,
) *Pipeline {
	if logger == nil {
		logger = slog.Default()
	}
	if opts.BaseDir == "" {
		opts.BaseDir = "."
	}
	if opts.MaxWorkers <= 0 {
		opts.MaxWorkers = 2
	}
	return &Pipeline{
		store:             store,
		booth:             boothClient,
		notifier:          notifier,
		summarizer:        summarizer,
		uploader:          uploader,
		logger:            logger,
		opts:              opts,
		resetUsers:        make(map[int64]struct{}),
		changelogFailures: make(map[string]changelogFailureState),
	}
}

func (p *Pipeline) workRoot() string       { return filepath.Join(p.opts.BaseDir, "work") }
func (p *Pipeline) versionJSONDir() string { return filepath.Join(p.opts.BaseDir, "version", "json") }
func (p *Pipeline) archiveRoot() string    { return filepath.Join(p.opts.BaseDir, "archive") }
func (p *Pipeline) changelogDir() string   { return filepath.Join(p.opts.BaseDir, "changelog") }

func (p *Pipeline) EnsureDirectories() error {
	dirs := []string{
		filepath.Join(p.opts.BaseDir, "version"),
		filepath.Join(p.opts.BaseDir, "version", "db"),
		p.versionJSONDir(),
		p.archiveRoot(),
		p.changelogDir(),
		p.workRoot(),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return fmt.Errorf("create directory %q: %w", d, err)
		}
	}
	return nil
}

// RunLoop executes check cycles repeatedly until ctx is canceled.
func (p *Pipeline) RunLoop(ctx context.Context) error {
	if err := p.EnsureDirectories(); err != nil {
		return err
	}

	for {
		p.RunCycle(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		nextAt := time.Now().Add(p.opts.RefreshInterval)
		p.logger.Info("BoothChecker cycle finished")
		p.logger.Info(fmt.Sprintf("Next check will be at %s", nextAt.Format("2006-01-02 15:04:05")))

		timer := time.NewTimer(p.opts.RefreshInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// RunCycle performs a single pass over all registered items using a bounded worker pool.
func (p *Pipeline) RunCycle(ctx context.Context) {
	p.logger.Info("BoothChecker cycle started")

	if err := recreateFolder(p.workRoot()); err != nil {
		p.logger.Error("Failed to recreate work folder", "error", err)
	}
	PruneOldArchives(p.archiveRoot(), p.opts.ArchiveRetentionDays, time.Now(), p.logger)

	p.resetMu.Lock()
	clear(p.resetUsers)
	p.resetMu.Unlock()

	items, err := p.store.GetBoothItems(ctx)
	if err != nil {
		p.logger.Error("Failed to load booth items from PostgreSQL", "error", err)
		return
	}
	p.logger.Info(fmt.Sprintf("Found %d items to check.", len(items)))

	if len(items) == 0 {
		return
	}

	sem := make(chan struct{}, p.opts.MaxWorkers)
	var wg sync.WaitGroup

	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break
		}
		if ctx.Err() != nil {
			<-sem
			break
		}

		wg.Add(1)
		go func(it db.CheckerItem) {
			defer wg.Done()
			defer func() { <-sem }()
			p.CheckItemSafely(ctx, it)
		}(item)
	}

	wg.Wait()
}

func (p *Pipeline) CheckItemSafely(ctx context.Context, item db.CheckerItem) {
	log := logging.WithOrder(p.logger, item.OrderNum)
	defer func() {
		if r := recover(); r != nil {
			log.Error("Panic recovered while checking item", "panic", r)
		}
	}()
	p.CheckItem(ctx, item)
}

func (p *Pipeline) CheckItem(ctx context.Context, item db.CheckerItem) {
	log := logging.WithOrder(p.logger, item.OrderNum)

	crawlRes, err := p.fetchBoothData(ctx, item, log)
	if err != nil {
		log.Debug("Crawling failed", "error", err)
		return
	}

	p.resetErrorOnce(item.DiscordUserID)

	product := crawlRes.Products[0]
	displayName := item.Name
	if displayName == "" {
		displayName = product.Name
	}

	versionFilePath := filepath.Join(p.versionJSONDir(), item.OrderNum+".json")
	versionFile, changed, err := p.loadAndCompareVersion(versionFilePath, crawlRes.ShortList, log)
	if err != nil {
		log.Error("Failed to load version file", "error", err)
		return
	}
	if !changed {
		return
	}

	localShortList := append([]string(nil), versionFile.ShortList...)
	localNameList := append([]string(nil), versionFile.NameList...)

	if err := os.MkdirAll(p.workRoot(), 0o755); err != nil {
		log.Error("Failed to create work root", "error", err)
		return
	}
	workDir, err := os.MkdirTemp(p.workRoot(), item.OrderNum+"_")
	if err != nil {
		log.Error("Failed to create per-item work directory", "error", err)
		return
	}
	downloadDir := filepath.Join(workDir, "download")
	processDir := filepath.Join(workDir, "process")
	if err := os.MkdirAll(downloadDir, 0o755); err != nil {
		_ = os.RemoveAll(workDir)
		log.Error("Failed to create download dir", "error", err)
		return
	}
	if err := os.MkdirAll(processDir, 0o755); err != nil {
		_ = os.RemoveAll(workDir)
		log.Error("Failed to create process dir", "error", err)
		return
	}

	var changelogHTMLPath string
	defer func() {
		_ = os.RemoveAll(workDir)
		if changelogHTMLPath != "" && !p.opts.DryRun {
			_ = os.Remove(changelogHTMLPath)
		}
	}()

	itemNameList, err := p.processFilesForChangelog(ctx, item, crawlRes.Downloads, localShortList, downloadDir, log)
	if err != nil {
		log.Error("Failed while downloading/archiving files", "error", err)
		return
	}

	var (
		s3ObjectURL   string
		summaryResult string
		newFBXRecords map[string]string
		diffFound     = changed
	)

	if item.ChangelogShow || item.FBXOnly {
		baseline := versionFile.Clone()
		res, clErr := p.generateChangelogAndSummary(ctx, item, crawlRes.Downloads, versionFile, downloadDir, processDir, log)
		if clErr != nil {
			attempts := p.RecordChangelogFailure(item.OrderNum, crawlRes.ShortList)
			if attempts < ChangelogMaxAttempts {
				log.Error(fmt.Sprintf(
					"변경점 분석 실패로 알림/버전 갱신을 건너뜁니다. 다음 사이클에 재시도합니다. (%d/%d, order %s): %v",
					attempts, ChangelogMaxAttempts, item.OrderNum, clErr,
				))
				return
			}
			log.Error(fmt.Sprintf(
				"변경점 분석이 %d회 연속 실패해 변경 내역 없이 알리고 버전 파일을 갱신합니다. (order %s): %v",
				attempts, item.OrderNum, clErr,
			))
			versionFile = baseline
			diffFound = true
			newFBXRecords = nil
			summaryResult = ChangelogFailedNote
		} else {
			p.ClearChangelogFailure(item.OrderNum)
			changelogHTMLPath = res.htmlPath
			s3ObjectURL = res.s3URL
			summaryResult = res.summary
			newFBXRecords = res.newFBXRecords
			if item.FBXOnly {
				diffFound = res.diffFound
			} else if item.ChangelogShow {
				diffFound = res.diffFound || diffFound
			}
		}
	}

	if item.FBXOnly && !diffFound {
		log.Info(fmt.Sprintf("FBX 변경점이 없어 알림을 건너뛰고 버전 파일만 %v(으)로 갱신합니다. (fbx_only)", crawlRes.ShortList))
		if err := p.updateVersionFile(versionFilePath, versionFile, itemNameList, crawlRes.ShortList, item.FBXOnly, newFBXRecords, log); err != nil {
			log.Error("Failed to update version file", "error", err)
		}
		return
	}

	thumb := PlaceholderThumbURL
	if len(crawlRes.Thumbnails) > 0 && crawlRes.Thumbnails[0] != "" {
		thumb = crawlRes.Thumbnails[0]
	}

	outcome := p.sendDiscordNotification(ctx, item, displayName, product.URL, thumb, localNameList, itemNameList, changelogHTMLPath, s3ObjectURL, summaryResult, log)
	switch outcome {
	case discord.DeliveryFailed:
		log.Error(fmt.Sprintf("Discord 전달이 확인되지 않아 버전 파일을 갱신하지 않습니다. 다음 사이클에 재발송됩니다. (order %s)", item.OrderNum))
		return
	case discord.DeliveryRejected:
		log.Error(fmt.Sprintf("재시도해도 전달할 수 없어 알림 없이 버전 파일을 갱신합니다. (order %s)", item.OrderNum))
	}

	if err := p.updateVersionFile(versionFilePath, versionFile, itemNameList, crawlRes.ShortList, item.FBXOnly, newFBXRecords, log); err != nil {
		log.Error("Failed to update version file", "error", err)
		return
	}
	p.ClearChangelogFailure(item.OrderNum)
}

func (p *Pipeline) fetchBoothData(ctx context.Context, item db.CheckerItem, log *slog.Logger) (*booth.CrawlResult, error) {
	var (
		res *booth.CrawlResult
		err error
	)
	if item.GiftItem {
		res, err = p.booth.CrawlingGift(ctx, item.OrderNum, item.SessionCookie)
	} else {
		res, err = p.booth.Crawling(ctx, item.OrderNum, []string{item.ItemNumber}, item.SessionCookie)
	}
	if err != nil || res == nil || len(res.Downloads) == 0 || len(res.Products) == 0 {
		msg := "Failed to crawl BOOTH page. The page structure might have changed or the session is invalid."
		if err != nil {
			log.Error(msg, "error", err)
		} else {
			log.Error(msg)
		}
		if !p.opts.DryRun && p.notifier != nil {
			if notifyErr := p.notifier.SendErrorMessage(ctx, item.DiscordChannelID, item.DiscordUserID); notifyErr != nil {
				log.Error("send_error_message 실패", "error", notifyErr)
			}
		}
		if err != nil {
			return nil, err
		}
		return nil, errors.New(msg)
	}
	return res, nil
}

func (p *Pipeline) loadAndCompareVersion(versionFilePath string, downloadShortList []string, log *slog.Logger) (*diff.VersionFile, bool, error) {
	vf, recreated, err := diff.LoadVersionFile(versionFilePath, p.opts.DryRun)
	if err != nil {
		return nil, false, err
	}
	if recreated {
		if p.opts.DryRun {
			log.Info("Dry run: version file not found or corrupted, simulating new item.")
		} else {
			log.Info("version file created or recreated.")
		}
	}

	if !diff.HasDownloadListChanged(vf.ShortList, downloadShortList) {
		log.Info("nothing has changed.")
		return nil, false, nil
	}
	if len(downloadShortList) == 0 {
		log.Error("BOOTH no responding, but change was detected.")
		return nil, false, nil
	}
	log.Info("something has changed.")
	return vf, true, nil
}

func (p *Pipeline) processFilesForChangelog(
	ctx context.Context,
	item db.CheckerItem,
	downloads []booth.DownloadEntry,
	localShortList []string,
	downloadDir string,
	log *slog.Logger,
) ([]string, error) {
	localSet := make(map[string]struct{}, len(localShortList))
	for _, id := range localShortList {
		localSet[id] = struct{}{}
	}

	archiveFolder := filepath.Join(p.archiveRoot(), item.OrderNum, time.Now().Format("20060102-150405"))
	shouldDownload := item.ChangelogShow || item.ArchiveThis || item.FBXOnly

	names := make([]string, 0, len(downloads))
	for _, dl := range downloads {
		names = append(names, dl.Filename)
		dlPath := filepath.Join(downloadDir, dl.Filename)

		if shouldDownload {
			log.Info(fmt.Sprintf("downloading %s to %s", dl.ID, dlPath))
			if err := p.booth.DownloadItem(ctx, dl.ID, dlPath, item.SessionCookie); err != nil {
				return nil, fmt.Errorf("download %s (%s): %w", dl.ID, dl.Filename, err)
			}
		}

		if item.ArchiveThis {
			if _, exists := localSet[dl.ID]; !exists {
				if err := os.MkdirAll(archiveFolder, 0o755); err != nil {
					return nil, err
				}
				archivePath := filepath.Join(archiveFolder, dl.Filename)
				if err := copyFile(dlPath, archivePath); err != nil {
					return nil, err
				}
			}
		}
	}
	return names, nil
}

type changelogResult struct {
	htmlPath      string
	s3URL         string
	summary       string
	diffFound     bool
	newFBXRecords map[string]string
}

func (p *Pipeline) generateChangelogAndSummary(
	ctx context.Context,
	item db.CheckerItem,
	downloads []booth.DownloadEntry,
	vf *diff.VersionFile,
	downloadDir string,
	processDir string,
	log *slog.Logger,
) (changelogResult, error) {
	if item.FBXOnly {
		return p.generateFBXChangelogAndSummary(ctx, item, downloads, vf, downloadDir, processDir, log)
	}

	savedPrehash := make(map[string]string)
	diff.MarkAll(vf.Files, diff.StatusDeleted, savedPrehash)

	for _, dl := range downloads {
		dlPath := filepath.Join(downloadDir, dl.Filename)
		log.Info(fmt.Sprintf("parsing %s structure", dl.Filename))
		if err := p.processFileTree(dlPath, dl.Filename, vf, item.Encoding, nil, processDir, false, nil, log); err != nil {
			log.Error(fmt.Sprintf("An error occurred while parsing %s: %v", dl.Filename, err))
			return changelogResult{}, fmt.Errorf("failed to parse %s: %w", dl.Filename, err)
		}
	}

	pathList := diff.GeneratePathInfo(vf.Files, savedPrehash)
	if len(pathList) == 0 {
		log.Info("No structural changes detected; skipping changelog generation.")
		return changelogResult{diffFound: false}, nil
	}

	tree := diff.BuildTree(pathList)
	htmlListItems := diff.TreeToHTML(tree)
	fullHTML := diff.RenderChangelogHTML(htmlListItems)

	htmlPath, relKey, err := p.writeChangelogHTML(fullHTML)
	if err != nil {
		return changelogResult{}, err
	}

	var summaryText string
	summaryInput := diff.FilesList(tree)
	if item.SummaryThis && p.summarizer != nil && summaryInput != "" {
		if !p.opts.DryRun {
			log.Info("Generating summary")
			summaryText = p.summarizer.Summarize(ctx, summaryInput)
			log.Debug("Generated summary", "text", summaryText)
		} else {
			log.Info("Dry run: Skipping summary generation.")
		}
	}

	s3URL := p.uploadChangelogIfConfigured(ctx, htmlPath, relKey, log)

	return changelogResult{
		htmlPath:  htmlPath,
		s3URL:     s3URL,
		summary:   summaryText,
		diffFound: true,
	}, nil
}

func (p *Pipeline) generateFBXChangelogAndSummary(
	ctx context.Context,
	item db.CheckerItem,
	downloads []booth.DownloadEntry,
	vf *diff.VersionFile,
	downloadDir string,
	processDir string,
	log *slog.Logger,
) (changelogResult, error) {
	previousFBX := vf.FBXFiles
	if previousFBX == nil {
		previousFBX = make(map[string]string)
	}
	currentFBX := make(map[string]string)

	for _, dl := range downloads {
		dlPath := filepath.Join(downloadDir, dl.Filename)
		log.Info(fmt.Sprintf("parsing %s structure (FBX only)", dl.Filename))
		if err := p.processFileTree(dlPath, dl.Filename, nil, item.Encoding, nil, processDir, true, currentFBX, log); err != nil {
			log.Error(fmt.Sprintf("An error occurred while parsing %s: %v", dl.Filename, err))
			return changelogResult{}, fmt.Errorf("failed to parse %s: %w", dl.Filename, err)
		}
	}

	added, changed, deleted := diff.CalculateFBXDiff(previousFBX, currentFBX)
	if len(added) == 0 && len(changed) == 0 && len(deleted) == 0 {
		log.Info("No FBX hash differences detected; skipping changelog generation.")
		return changelogResult{diffFound: false, newFBXRecords: currentFBX}, nil
	}

	pathList := diff.BuildFBXPathList(added, changed, deleted)
	tree := diff.BuildTree(pathList)
	summaryInput := diff.FilesList(tree)

	var (
		htmlPath    string
		s3URL       string
		summaryText string
	)

	if item.SummaryThis && p.summarizer != nil && summaryInput != "" {
		if !p.opts.DryRun {
			log.Info("Generating summary")
			summaryText = p.summarizer.Summarize(ctx, summaryInput)
			log.Debug("Generated summary", "text", summaryText)
		} else {
			log.Info("Dry run: Skipping summary generation.")
		}
	}

	if item.ChangelogShow {
		htmlListItems := diff.TreeToHTML(tree)
		fullHTML := diff.RenderChangelogHTML(htmlListItems)
		var relKey string
		var err error
		htmlPath, relKey, err = p.writeChangelogHTML(fullHTML)
		if err != nil {
			return changelogResult{}, err
		}
		s3URL = p.uploadChangelogIfConfigured(ctx, htmlPath, relKey, log)
	}

	return changelogResult{
		htmlPath:      htmlPath,
		s3URL:         s3URL,
		summary:       summaryText,
		diffFound:     true,
		newFBXRecords: currentFBX,
	}, nil
}

func (p *Pipeline) writeChangelogHTML(content string) (fullPath string, relKey string, err error) {
	if err := os.MkdirAll(p.changelogDir(), 0o755); err != nil {
		return "", "", err
	}
	filename := uuid.NewString() + ".html"
	fullPath = filepath.Join(p.changelogDir(), filename)
	relKey = "changelog/" + filename
	if err := os.WriteFile(fullPath, []byte(content), 0o644); err != nil {
		return "", "", err
	}
	return fullPath, relKey, nil
}

func (p *Pipeline) uploadChangelogIfConfigured(ctx context.Context, htmlPath, relKey string, log *slog.Logger) string {
	if p.uploader == nil {
		return ""
	}
	if p.opts.DryRun {
		log.Info("Dry run: Skipping changelog upload to S3.")
		return ""
	}
	url, err := p.uploader.UploadHTML(ctx, htmlPath, relKey)
	if err != nil {
		log.Error("Error occurred while uploading changelog to S3", "error", err)
		return ""
	}
	log.Info("Changelog uploaded to S3")
	return url
}

func (p *Pipeline) processFileTree(
	inputPath string,
	filename string,
	vf *diff.VersionFile,
	encoding string,
	currentPath []string,
	processDir string,
	fbxOnly bool,
	fbxRecords map[string]string,
	log *slog.Logger,
) error {
	nextPath := append(currentPath, filename)
	pathStr := strings.Join(nextPath, "/")

	info, err := os.Stat(inputPath)
	if err != nil {
		return err
	}
	isDir := info.IsDir()

	fileHash := diff.DirectoryHash
	if !isDir {
		fileHash, err = archive.CalcFileMD5(inputPath)
		if err != nil {
			return err
		}
	}

	processPath := filepath.Join(processDir, filepath.FromSlash(pathStr))
	archType, err := tryExtract(inputPath, filename, processPath, encoding, processDir, isDir, log)
	if err != nil {
		log.Error(fmt.Sprintf("error occurred on extracting %s: %v", filename, err))
		return err
	}

	if !fbxOnly {
		diff.UpsertNode(vf, nextPath, fileHash)
	} else if !isDir && strings.HasSuffix(strings.ToLower(filename), ".fbx") && fbxRecords != nil {
		fbxRecords[pathStr] = fileHash
	}

	if archType != archive.TypeNormal || isDirPath(processPath) {
		entries, err := os.ReadDir(processPath)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			childPath := filepath.Join(processPath, entry.Name())
			if err := p.processFileTree(childPath, entry.Name(), vf, encoding, nextPath, processDir, fbxOnly, fbxRecords, log); err != nil {
				return err
			}
		}
	}

	return endFileProcess(archType, processPath)
}

func tryExtract(inputPath, inputFilename, outputPath, encoding, tempDir string, isDir bool, log *slog.Logger) (archive.ArchiveType, error) {
	if isDir {
		if filepath.Clean(inputPath) != filepath.Clean(outputPath) {
			if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
				return archive.TypeNormal, err
			}
			if err := os.Rename(inputPath, outputPath); err != nil {
				return archive.TypeNormal, err
			}
		}
		return archive.TypeNormal, nil
	}

	archType := archive.DetectType(inputPath)
	if archType == archive.TypeNormal {
		if filepath.Clean(inputPath) == filepath.Clean(outputPath) {
			return archType, nil
		}
		if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
			return archType, err
		}
		if err := os.Rename(inputPath, outputPath); err != nil {
			return archType, err
		}
		return archType, nil
	}

	tmpArchive := filepath.Join(tempDir, fmt.Sprintf("__extract_tmp_%s_%s", uuid.NewString()[:8], filepath.Base(inputFilename)))
	if err := os.Rename(inputPath, tmpArchive); err != nil {
		return archType, err
	}
	defer os.Remove(tmpArchive)

	if err := os.MkdirAll(outputPath, 0o755); err != nil {
		return archType, err
	}

	switch archType {
	case archive.TypeZip:
		if err := archive.ExtractZip(tmpArchive, outputPath, encoding, log); err != nil {
			return archType, err
		}
	case archive.TypeUnityPackage:
		if err := archive.ExtractUnityPackage(tmpArchive, outputPath, tempDir); err != nil {
			return archType, err
		}
	}
	return archType, nil
}

func endFileProcess(archType archive.ArchiveType, processPath string) error {
	if archType != archive.TypeNormal {
		return os.RemoveAll(processPath)
	}
	return os.Remove(processPath)
}

func isDirPath(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func (p *Pipeline) sendDiscordNotification(
	ctx context.Context,
	item db.CheckerItem,
	displayName string,
	productURL string,
	thumb string,
	localNameList []string,
	itemNameList []string,
	changelogHTMLPath string,
	s3ObjectURL string,
	summaryResult string,
	log *slog.Logger,
) discord.DeliveryOutcome {
	if p.opts.DryRun {
		log.Info("Dry run: Skipping Discord notification.")
		return discord.DeliveryDelivered
	}
	if p.notifier == nil {
		log.Error("Discord notifier is nil")
		return discord.DeliveryFailed
	}

	author := p.booth.CrawlingProduct(ctx, productURL)
	outcome := p.notifier.SendUpdateMessage(ctx, discord.UpdateMessage{
		Name:             displayName,
		URL:              productURL,
		ThumbURL:         thumb,
		ItemNumber:       item.ItemNumber,
		LocalVersionList: strings.Join(localNameList, "\n"),
		DownloadNameList: strings.Join(itemNameList, "\n"),
		Author:           author,
		NumberShow:       item.NumberShow,
		ChangelogShow:    item.ChangelogShow,
		ChannelID:        item.DiscordChannelID,
		S3ObjectURL:      s3ObjectURL,
		Summary:          summaryResult,
	})
	if outcome != discord.DeliveryDelivered {
		return outcome
	}

	// Best-effort changelog HTML attachment when S3 is not configured.
	if item.ChangelogShow && changelogHTMLPath != "" && !p.opts.S3Configured {
		if err := p.notifier.SendChangelogFile(ctx, item.DiscordChannelID, changelogHTMLPath); err != nil {
			log.Error("send_changelog 전송 실패(알림은 전달됨)", "error", err)
		} else {
			log.Info("send_changelog 전송 성공")
		}
	}

	return discord.DeliveryDelivered
}

func (p *Pipeline) updateVersionFile(
	versionFilePath string,
	vf *diff.VersionFile,
	itemNameList []string,
	downloadShortList []string,
	fbxOnly bool,
	newFBXRecords map[string]string,
	log *slog.Logger,
) error {
	if p.opts.DryRun {
		log.Info(fmt.Sprintf("Dry run: Skipping version file update for %s.", versionFilePath))
		return nil
	}

	if !fbxOnly {
		diff.CleanupFiles(vf.Files)
	} else {
		vf.Files = make(map[string]*diff.FileNode)
	}

	vf.NameList = append([]string{}, itemNameList...)
	vf.ShortList = append([]string{}, downloadShortList...)
	if newFBXRecords != nil {
		vf.FBXFiles = newFBXRecords
	} else if vf.FBXFiles == nil {
		vf.FBXFiles = make(map[string]string)
	}

	return diff.SaveVersionFileAtomic(versionFilePath, vf)
}

func (p *Pipeline) RecordChangelogFailure(orderNum string, downloadShortList []string) int {
	key := sortedKey(downloadShortList)
	p.failMu.Lock()
	defer p.failMu.Unlock()

	prev := p.changelogFailures[orderNum]
	count := 1
	if prev.downloadSetKey == key {
		count = prev.count + 1
	}
	p.changelogFailures[orderNum] = changelogFailureState{downloadSetKey: key, count: count}
	return count
}

func (p *Pipeline) ClearChangelogFailure(orderNum string) {
	p.failMu.Lock()
	delete(p.changelogFailures, orderNum)
	p.failMu.Unlock()
}

func (p *Pipeline) HasChangelogFailure(orderNum string) bool {
	p.failMu.Lock()
	_, ok := p.changelogFailures[orderNum]
	p.failMu.Unlock()
	return ok
}

func (p *Pipeline) resetErrorOnce(userID int64) {
	if p.opts.DryRun || p.notifier == nil || userID == 0 {
		return
	}
	p.resetMu.Lock()
	if _, seen := p.resetUsers[userID]; seen {
		p.resetMu.Unlock()
		return
	}
	p.resetUsers[userID] = struct{}{}
	p.resetMu.Unlock()

	p.notifier.ResetErrorCount(userID)
}

func sortedKey(items []string) string {
	cp := append([]string(nil), items...)
	sort.Strings(cp)
	return strings.Join(cp, "\x00")
}

func recreateFolder(path string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return os.MkdirAll(path, 0o755)
}

// PruneOldArchives deletes archive/<order_num>/<timestamp>/ folders older than
// retentionDays. retentionDays <= 0 disables pruning.
func PruneOldArchives(basePath string, retentionDays int, now time.Time, log *slog.Logger) {
	if retentionDays <= 0 {
		return
	}
	orderEntries, err := os.ReadDir(basePath)
	if err != nil {
		return
	}
	cutoff := now.Add(-time.Duration(retentionDays) * 24 * time.Hour)

	for _, orderEntry := range orderEntries {
		if !orderEntry.IsDir() {
			continue
		}
		orderPath := filepath.Join(basePath, orderEntry.Name())
		tsEntries, err := os.ReadDir(orderPath)
		if err != nil {
			continue
		}
		for _, tsEntry := range tsEntries {
			if !tsEntry.IsDir() {
				continue
			}
			tsPath := filepath.Join(orderPath, tsEntry.Name())
			info, err := tsEntry.Info()
			if err != nil {
				continue
			}
			if info.ModTime().Before(cutoff) {
				if log != nil {
					log.Info(fmt.Sprintf("Pruning old archive: %s", tsPath))
				}
				_ = os.RemoveAll(tsPath)
			}
		}
		if remaining, err := os.ReadDir(orderPath); err == nil && len(remaining) == 0 {
			_ = os.Remove(orderPath)
		}
	}
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
