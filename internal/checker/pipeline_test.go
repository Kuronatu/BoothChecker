package checker

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Kuronatu/BoothChecker/internal/booth"
	"github.com/Kuronatu/BoothChecker/internal/db"
	"github.com/Kuronatu/BoothChecker/internal/diff"
	"github.com/Kuronatu/BoothChecker/internal/discord"
)

type fakeStore struct {
	items []db.CheckerItem
}

func (f *fakeStore) GetBoothItems(context.Context) ([]db.CheckerItem, error) {
	return f.items, nil
}

type fakeBooth struct {
	zipData []byte
}

func (f *fakeBooth) Crawling(_ context.Context, _ string, _ []string, _ string) (*booth.CrawlResult, error) {
	return &booth.CrawlResult{
		Downloads: []booth.DownloadEntry{{ID: "900", Filename: "item.zip"}},
		Products:  []booth.ProductInfo{{Name: "Item", URL: "https://booth.pm/ja/items/1"}},
		ShortList: []string{"900"},
	}, nil
}

func (f *fakeBooth) CrawlingGift(ctx context.Context, orderNum, cookie string) (*booth.CrawlResult, error) {
	return f.Crawling(ctx, orderNum, nil, cookie)
}

func (f *fakeBooth) DownloadItem(_ context.Context, _ string, fp string, _ string) error {
	return os.WriteFile(fp, f.zipData, 0o644)
}

func (f *fakeBooth) CrawlingProduct(_ context.Context, _ string) *booth.AuthorInfo {
	return nil
}

type fakeNotifier struct {
	outcome        discord.DeliveryOutcome
	changelogErr   error
	sentMessages   []discord.UpdateMessage
	sentChangelogs []string
	events         []string
}

func (f *fakeNotifier) SendUpdateMessage(_ context.Context, msg discord.UpdateMessage) discord.DeliveryOutcome {
	f.events = append(f.events, "send_message")
	f.sentMessages = append(f.sentMessages, msg)
	if f.outcome == "" {
		return discord.DeliveryDelivered
	}
	return f.outcome
}

func (f *fakeNotifier) SendChangelogFile(_ context.Context, _ int64, filePath string) error {
	f.events = append(f.events, "send_changelog")
	f.sentChangelogs = append(f.sentChangelogs, filePath)
	return f.changelogErr
}

func (f *fakeNotifier) SendErrorMessage(_ context.Context, _, _ int64) error {
	f.events = append(f.events, "send_error_message")
	return nil
}

func (f *fakeNotifier) ResetErrorCount(_ int64) {}

func makeZipBytes(t *testing.T, names []string, utf8Flag, encrypted bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	placeholders := make(map[string][]byte)
	for i, name := range names {
		raw := []byte(name)
		hdrName := name
		if !utf8Flag {
			ph := strings.Repeat(string(byte('A'+i)), len(raw))
			placeholders[ph] = raw
			hdrName = ph
		}
		h := &zip.FileHeader{Name: hdrName, Method: zip.Store}
		if utf8Flag {
			h.Flags |= 0x800
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("data"))
	}
	_ = zw.Close()

	data := buf.Bytes()
	for ph, raw := range placeholders {
		data = bytes.ReplaceAll(data, []byte(ph), raw)
	}
	if !utf8Flag {
		for _, pair := range []struct {
			sig []byte
			off int
		}{{[]byte("PK\x03\x04"), 7}, {[]byte("PK\x01\x02"), 9}} {
			pos := 0
			for {
				idx := bytes.Index(data[pos:], pair.sig)
				if idx < 0 {
					break
				}
				data[pos+idx+pair.off] &^= 0x08
				pos += idx + 4
			}
		}
	}
	if encrypted {
		for _, pair := range []struct {
			sig []byte
			off int
		}{{[]byte("PK\x03\x04"), 6}, {[]byte("PK\x01\x02"), 8}} {
			pos := 0
			for {
				idx := bytes.Index(data[pos:], pair.sig)
				if idx < 0 {
					break
				}
				data[pos+idx+pair.off] |= 0x01
				pos += idx + 4
			}
		}
	}
	return data
}

type harness struct {
	t        *testing.T
	dir      string
	booth    *fakeBooth
	notifier *fakeNotifier
	pipeline *Pipeline
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	fb := &fakeBooth{zipData: makeZipBytes(t, []string{"readme.txt"}, true, false)}
	fn := &fakeNotifier{outcome: discord.DeliveryDelivered}
	p := NewPipeline(&fakeStore{}, fb, fn, nil, nil, nil, Options{
		BaseDir:              dir,
		RefreshInterval:      time.Second,
		ArchiveRetentionDays: 30,
		MaxWorkers:           1,
	})
	if err := p.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, dir: dir, booth: fb, notifier: fn, pipeline: p}
}

func (h *harness) writeVersion(vf *diff.VersionFile) {
	h.t.Helper()
	if err := diff.SaveVersionFileAtomic(filepath.Join(h.dir, "version", "json", "111.json"), vf); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) readVersion() *diff.VersionFile {
	h.t.Helper()
	raw, err := os.ReadFile(filepath.Join(h.dir, "version", "json", "111.json"))
	if err != nil {
		h.t.Fatal(err)
	}
	var vf diff.VersionFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		h.t.Fatal(err)
	}
	vf.EnsureInitialized()
	return &vf
}

func (h *harness) runCycle(encoding string, fbxOnly, summaryThis bool) []string {
	h.notifier.events = nil
	h.notifier.sentMessages = nil
	h.notifier.sentChangelogs = nil

	item := db.CheckerItem{
		OrderNum:         "111",
		ItemNumber:       "1",
		Encoding:         encoding,
		NumberShow:       true,
		ChangelogShow:    true,
		SummaryThis:      summaryThis,
		FBXOnly:          fbxOnly,
		SessionCookie:    "cookie",
		DiscordUserID:    1,
		DiscordChannelID: 42,
	}
	h.pipeline.CheckItem(context.Background(), item)
	return append([]string(nil), h.notifier.events...)
}

func TestDisabledSummaryWorksForRegularAndFBX(t *testing.T) {
	for _, fbxOnly := range []bool{false, true} {
		h := newHarness(t)
		h.booth.zipData = makeZipBytes(t, []string{"model.fbx"}, true, false)
		events := h.runCycle("shift_jis", fbxOnly, true)
		if !reflect.DeepEqual(events, []string{"send_message", "send_changelog"}) {
			t.Fatalf("fbxOnly=%v events = %v", fbxOnly, events)
		}
		if h.notifier.sentMessages[0].Summary != "" {
			t.Fatalf("expected empty summary when summarizer is nil, got %q", h.notifier.sentMessages[0].Summary)
		}
	}
}

func TestChangelogRetryCapAndFallback(t *testing.T) {
	t.Run("regular mode falls back after cap and preserves baseline tree", func(t *testing.T) {
		h := newHarness(t)
		h.booth.zipData = makeZipBytes(t, []string{"model.fbx"}, true, true)
		h.writeVersion(&diff.VersionFile{
			ShortList: []string{"800"},
			NameList:  []string{"old.zip"},
			Files:     map[string]*diff.FileNode{"old.zip": {Hash: "abc"}},
			FBXFiles:  map[string]string{},
		})

		for i := 0; i < ChangelogMaxAttempts-1; i++ {
			if ev := h.runCycle("shift_jis", false, false); len(ev) != 0 {
				t.Fatalf("attempt %d: expected no events, got %v", i+1, ev)
			}
			if !reflect.DeepEqual(h.readVersion().ShortList, []string{"800"}) {
				t.Fatalf("version advanced prematurely")
			}
		}

		ev := h.runCycle("shift_jis", false, false)
		if !reflect.DeepEqual(ev, []string{"send_message"}) {
			t.Fatalf("final attempt events = %v, want [send_message]", ev)
		}
		if h.notifier.sentMessages[0].Summary != ChangelogFailedNote {
			t.Fatalf("summary = %q, want %q", h.notifier.sentMessages[0].Summary, ChangelogFailedNote)
		}
		saved := h.readVersion()
		if !reflect.DeepEqual(saved.ShortList, []string{"900"}) {
			t.Fatalf("saved ShortList = %v", saved.ShortList)
		}
		if saved.Files["old.zip"] == nil || saved.Files["old.zip"].Hash != "abc" {
			t.Fatalf("baseline file tree was not preserved: %+v", saved.Files)
		}
		if h.pipeline.HasChangelogFailure("111") {
			t.Fatalf("changelog failure counter was not cleared")
		}

		if ev := h.runCycle("shift_jis", false, false); len(ev) != 0 {
			t.Fatalf("subsequent cycle should detect no change, got %v", ev)
		}
	})

	t.Run("fbx_only also falls back after cap", func(t *testing.T) {
		h := newHarness(t)
		h.booth.zipData = makeZipBytes(t, []string{"model.fbx"}, true, true)
		for i := 0; i < ChangelogMaxAttempts-1; i++ {
			if ev := h.runCycle("shift_jis", true, false); len(ev) != 0 {
				t.Fatalf("attempt %d: unexpected events %v", i+1, ev)
			}
		}
		if ev := h.runCycle("shift_jis", true, false); !reflect.DeepEqual(ev, []string{"send_message"}) {
			t.Fatalf("events = %v, want [send_message]", ev)
		}
		if !reflect.DeepEqual(h.readVersion().ShortList, []string{"900"}) {
			t.Fatalf("version not advanced")
		}
	})

	t.Run("new download set restarts failure count", func(t *testing.T) {
		h := newHarness(t)
		if c := h.pipeline.RecordChangelogFailure("111", []string{"1"}); c != 1 {
			t.Fatalf("got %d, want 1", c)
		}
		if c := h.pipeline.RecordChangelogFailure("111", []string{"1"}); c != 2 {
			t.Fatalf("got %d, want 2", c)
		}
		if c := h.pipeline.RecordChangelogFailure("111", []string{"2"}); c != 1 {
			t.Fatalf("got %d, want 1", c)
		}
	})
}

func TestZipUTF8NamesWithoutFlagUnderShiftJIS(t *testing.T) {
	h := newHarness(t)
	h.booth.zipData = makeZipBytes(t, []string{"モデル_一覧.fbx"}, false, false)

	ev := h.runCycle("shift_jis", false, false)
	if !reflect.DeepEqual(ev, []string{"send_message", "send_changelog"}) {
		t.Fatalf("events = %v", ev)
	}
	files := h.readVersion().Files["item.zip"].Files
	if _, ok := files["モデル_一覧.fbx"]; !ok {
		t.Fatalf("expected モデル_一覧.fbx in version files, got %+v", files)
	}
}

func TestDeliveryOutcomes(t *testing.T) {
	t.Run("changelog upload failure does not resend embed", func(t *testing.T) {
		h := newHarness(t)
		h.notifier.changelogErr = errors.New("upload timeout")
		ev := h.runCycle("shift_jis", false, false)
		if !reflect.DeepEqual(ev, []string{"send_message", "send_changelog"}) {
			t.Fatalf("events = %v", ev)
		}
		if !reflect.DeepEqual(h.readVersion().ShortList, []string{"900"}) {
			t.Fatalf("version must advance after embed succeeded")
		}
		if ev2 := h.runCycle("shift_jis", false, false); len(ev2) != 0 {
			t.Fatalf("embed resent on next cycle: %v", ev2)
		}
	})

	t.Run("permanent rejection advances version", func(t *testing.T) {
		h := newHarness(t)
		h.notifier.outcome = discord.DeliveryRejected
		ev := h.runCycle("shift_jis", false, false)
		if !reflect.DeepEqual(ev, []string{"send_message"}) {
			t.Fatalf("events = %v", ev)
		}
		if !reflect.DeepEqual(h.readVersion().ShortList, []string{"900"}) {
			t.Fatalf("version should advance on permanent rejection")
		}
	})

	t.Run("transient failure keeps version for retry", func(t *testing.T) {
		h := newHarness(t)
		h.notifier.outcome = discord.DeliveryFailed
		ev := h.runCycle("shift_jis", false, false)
		if !reflect.DeepEqual(ev, []string{"send_message"}) {
			t.Fatalf("events = %v", ev)
		}
		if len(h.readVersion().ShortList) != 0 {
			t.Fatalf("version should stay empty on transient failure")
		}

		h.notifier.outcome = discord.DeliveryDelivered
		ev2 := h.runCycle("shift_jis", false, false)
		if !reflect.DeepEqual(ev2, []string{"send_message", "send_changelog"}) {
			t.Fatalf("retry events = %v", ev2)
		}
		if !reflect.DeepEqual(h.readVersion().ShortList, []string{"900"}) {
			t.Fatalf("version should advance after retry succeeded")
		}
	})
}

func TestPruneOldArchives(t *testing.T) {
	base := t.TempDir()
	now := time.Now()
	oldDir := filepath.Join(base, "order1", "20200101-000000")
	freshDir := filepath.Join(base, "order2", "20261216-000000")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(freshDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldTime := now.Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(oldDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	PruneOldArchives(base, 30, now, nil)

	if _, err := os.Stat(filepath.Join(base, "order1")); !os.IsNotExist(err) {
		t.Fatalf("expected old order1 folder to be pruned")
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("expected freshDir to remain, err=%v", err)
	}
}

type failingUploader struct{}

func (failingUploader) UploadHTML(_ context.Context, _, _ string) (string, error) {
	return "", errors.New("s3 upload failed")
}

func makeUnityPackageBytes(t *testing.T, assets map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	i := 0
	for assetPath, body := range assets {
		i++
		guid := "guid" + string(rune('a'+i))
		for name, content := range map[string][]byte{
			guid + "/pathname": []byte(assetPath + "\n"),
			guid + "/asset":    body,
		} {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(content); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

func TestNestedZipWithUnityPackageFBXTrackingAndNoDiffSkip(t *testing.T) {
	h := newHarness(t)
	upkg := makeUnityPackageBytes(t, map[string][]byte{
		"Assets/Avatar/FBX/Body.fbx": []byte("fbx-v1"),
		"Assets/Avatar/readme.txt":   []byte("notes-v1"),
	})

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	w, err := zw.Create("Avatar.unitypackage")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.Write(upkg)
	_ = zw.Close()

	h.booth.zipData = zipBuf.Bytes()

	// First cycle: discovers nested FBX inside unitypackage inside zip.
	ev := h.runCycle("shift_jis", true, false)
	if !reflect.DeepEqual(ev, []string{"send_message", "send_changelog"}) {
		t.Fatalf("first cycle events = %v", ev)
	}
	saved := h.readVersion()
	key := "item.zip/Avatar.unitypackage/Assets/Avatar/FBX/Body.fbx"
	if saved.FBXFiles[key] == "" {
		t.Fatalf("expected nested FBX key %q in %+v", key, saved.FBXFiles)
	}

	// Second cycle: download ID changes, non-FBX file changes, FBX hash unchanged -> no notification, version updated.
	upkg2 := makeUnityPackageBytes(t, map[string][]byte{
		"Assets/Avatar/FBX/Body.fbx": []byte("fbx-v1"),
		"Assets/Avatar/readme.txt":   []byte("notes-v2"),
	})
	zipBuf.Reset()
	zw2 := zip.NewWriter(&zipBuf)
	w2, _ := zw2.Create("Avatar.unitypackage")
	_, _ = w2.Write(upkg2)
	_ = zw2.Close()
	h.booth.zipData = zipBuf.Bytes()

	// Simulate previous short-list differing so download triggers.
	saved.ShortList = []string{"899"}
	h.writeVersion(saved)

	ev2 := h.runCycle("shift_jis", true, false)
	if len(ev2) != 0 {
		t.Fatalf("expected no notification when FBX hash unchanged, got %v", ev2)
	}
	if !reflect.DeepEqual(h.readVersion().ShortList, []string{"900"}) {
		t.Fatalf("expected short-list to advance even when FBX notification skipped")
	}
}

func TestS3UploadFailureDoesNotFallBackToDiscordAttachment(t *testing.T) {
	dir := t.TempDir()
	fb := &fakeBooth{zipData: makeZipBytes(t, []string{"readme.txt"}, true, false)}
	fn := &fakeNotifier{outcome: discord.DeliveryDelivered}
	p := NewPipeline(&fakeStore{}, fb, fn, nil, failingUploader{}, nil, Options{
		BaseDir:              dir,
		RefreshInterval:      time.Second,
		ArchiveRetentionDays: 30,
		MaxWorkers:           1,
		S3Configured:         true,
	})
	if err := p.EnsureDirectories(); err != nil {
		t.Fatal(err)
	}

	p.CheckItem(context.Background(), db.CheckerItem{
		OrderNum:         "111",
		ItemNumber:       "1",
		Encoding:         "shift_jis",
		NumberShow:       true,
		ChangelogShow:    true,
		SessionCookie:    "cookie",
		DiscordUserID:    1,
		DiscordChannelID: 42,
	})

	if !reflect.DeepEqual(fn.events, []string{"send_message"}) {
		t.Fatalf("events = %v, want [send_message] only (no fallback attachment when s3 configured)", fn.events)
	}
}
