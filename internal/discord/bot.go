package discord

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/Kuronatu/BoothChecker/internal/booth"
	"github.com/Kuronatu/BoothChecker/internal/db"
)

const (
	EmbedTitleLimit = 256
	EmbedFieldLimit = 1024

	colorBlurple = 0x5865F2
	colorRed     = 0xED4245
	boothIconURL = "https://booth.pm/static-images/pwa/icon_size_128.png"
)

type DeliveryOutcome string

const (
	DeliveryDelivered DeliveryOutcome = "delivered"
	DeliveryFailed    DeliveryOutcome = "failed"   // transient (network/5xx/429): retry next cycle
	DeliveryRejected  DeliveryOutcome = "rejected" // permanent (4xx): advance version without retrying
)

type UpdateMessage struct {
	Name             string
	URL              string
	ThumbURL         string
	ItemNumber       string
	LocalVersionList string
	DownloadNameList string
	Author           *booth.AuthorInfo
	NumberShow       bool
	ChangelogShow    bool
	ChannelID        int64
	S3ObjectURL      string
	Summary          string
}

type Store interface {
	AddBoothAccount(ctx context.Context, sessionCookie string, discordUserID int64) (*db.BoothAccount, error)
	AddBoothItem(ctx context.Context, params db.AddItemParams, lookup db.OrderLookup) (string, error)
	DelBoothAccount(ctx context.Context, discordUserID int64) (int64, error)
	DelBoothItem(ctx context.Context, discordUserID int64, itemNumber string) (db.DeleteItemResult, error)
	ListBoothItems(ctx context.Context, discordUserID, discordChannelID int64) ([]string, error)
	UpdateDiscordNotiChannel(ctx context.Context, discordUserID, discordChannelID int64, itemNumber string) (int64, error)
	GetBoothItemCount(ctx context.Context, discordUserID int64) (int, error)
}

type Bot struct {
	session        *discordgo.Session
	store          Store
	orderLookup    db.OrderLookup
	logger         *slog.Logger
	defaultFBXOnly bool

	seoulLoc  *time.Location
	readyOnce sync.Once
	readyCh   chan struct{}

	errMu         sync.Mutex
	errorCounts   map[int64]int
	notifiedUsers map[int64]struct{}
}

func NewBot(token string, store Store, orderLookup db.OrderLookup, defaultFBXOnly bool, logger *slog.Logger) (*Bot, error) {
	if logger == nil {
		logger = slog.Default()
	}
	sess, err := discordgo.New("Bot " + token)
	if err != nil {
		return nil, fmt.Errorf("create discord session: %w", err)
	}
	sess.Identify.Intents = discordgo.IntentsGuilds |
		discordgo.IntentsGuildMessages |
		discordgo.IntentsDirectMessages |
		discordgo.IntentMessageContent

	loc, err := time.LoadLocation("Asia/Seoul")
	if err != nil {
		loc = time.FixedZone("KST", 9*3600)
	}

	b := &Bot{
		session:        sess,
		store:          store,
		orderLookup:    orderLookup,
		logger:         logger,
		defaultFBXOnly: defaultFBXOnly,
		seoulLoc:       loc,
		readyCh:        make(chan struct{}),
		errorCounts:    make(map[int64]int),
		notifiedUsers:  make(map[int64]struct{}),
	}

	sess.AddHandler(b.onReady)
	sess.AddHandler(b.onInteractionCreate)

	return b, nil
}

func (b *Bot) Start(ctx context.Context) error {
	if err := b.session.Open(); err != nil {
		return fmt.Errorf("open discord gateway: %w", err)
	}

	select {
	case <-b.readyCh:
		return nil
	case <-time.After(30 * time.Second):
		b.logger.Warn("Timed out waiting for Discord Ready event; continuing startup")
		return nil
	case <-ctx.Done():
		_ = b.session.Close()
		return ctx.Err()
	}
}

func (b *Bot) Close() error {
	if b != nil && b.session != nil {
		return b.session.Close()
	}
	return nil
}

func (b *Bot) onReady(s *discordgo.Session, r *discordgo.Ready) {
	if err := s.UpdateWatchStatus(0, "BOOTH.pm"); err != nil {
		b.logger.Warn("Failed to set Discord presence", "error", err)
	}
	b.logger.Info(fmt.Sprintf("Logged in as %s", r.User.String()))

	cmds := b.commandDefinitions()
	synced, err := s.ApplicationCommandBulkOverwrite(r.User.ID, "", cmds)
	if err != nil {
		b.logger.Error("Error syncing commands", "error", err)
	} else {
		b.logger.Info(fmt.Sprintf("Synced %d command(s)", len(synced)))
	}

	b.readyOnce.Do(func() { close(b.readyCh) })
}

func (b *Bot) commandDefinitions() []*discordgo.ApplicationCommand {
	return []*discordgo.ApplicationCommand{
		{
			Name:        "booth",
			Description: "BOOTH 계정 등록",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "cookie",
					Description: `BOOTH.pm의 "_plaza_session_nktz7u"의 쿠키 값을 입력 해주세요`,
					Required:    true,
				},
			},
		},
		{
			Name:        "item_add",
			Description: "BOOTH 아이템 등록",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "item_number",
					Description: "BOOTH 상품 번호를 입력 해주세요",
					Required:    true,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "item_name",
					Description: "아이템 이름을 입력 해주세요",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "order_number",
					Description: "수동으로 주문 번호를 입력해야 할 때에 사용",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "intent_encoding",
					Description: "아이템 이름의 인코딩 방식을 입력해주세요 (기본값: shift_jis)",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionBoolean,
					Name:        "summary_this",
					Description: "업데이트 내용 요약 (기본값: True)",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionBoolean,
					Name:        "fbx_only",
					Description: fmt.Sprintf("FBX 변경점만 확인 (기본값: %v)", b.defaultFBXOnly),
					Required:    false,
				},
			},
		},
		{
			Name:        "booth_del",
			Description: "BOOTH 계정 등록 해제",
		},
		{
			Name:        "item_del",
			Description: "BOOTH 아이템 삭제",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "item",
					Description: "BOOTH 상품 번호를 입력해주세요",
					Required:    true,
				},
			},
		},
		{
			Name:        "item_list",
			Description: "아이템 목록 확인",
		},
		{
			Name:        "noti_update",
			Description: "업데이트 알림을 받을 채널 설정",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "item_number",
					Description: "이 채널에서 업데이트 알림을 받을 아이템 번호를 입력해주세요",
					Required:    true,
				},
			},
		},
	}
}

func (b *Bot) onInteractionCreate(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if i.Type != discordgo.InteractionApplicationCommand {
		return
	}
	data := i.ApplicationCommandData()
	userID, err := interactionUserID(i.Interaction)
	if err != nil {
		b.respondEphemeral(s, i.Interaction, fmt.Sprintf("사용자 정보를 확인할 수 없습니다: %v", err))
		return
	}
	channelID, err := strconv.ParseInt(i.ChannelID, 10, 64)
	if err != nil {
		b.respondEphemeral(s, i.Interaction, fmt.Sprintf("채널 정보를 확인할 수 없습니다: %v", err))
		return
	}

	opts := optionMap(data.Options)

	switch data.Name {
	case "booth":
		go b.handleBooth(s, i.Interaction, userID, opts)
	case "item_add":
		go b.handleItemAdd(s, i.Interaction, userID, channelID, opts)
	case "booth_del":
		go b.handleBoothDel(s, i.Interaction, userID)
	case "item_del":
		go b.handleItemDel(s, i.Interaction, userID, opts)
	case "item_list":
		go b.handleItemList(s, i.Interaction, userID, channelID)
	case "noti_update":
		go b.handleNotiUpdate(s, i.Interaction, userID, channelID, opts)
	}
}

func (b *Bot) handleBooth(s *discordgo.Session, i *discordgo.Interaction, userID int64, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	cookie := stringOpt(opts, "cookie", "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := b.store.AddBoothAccount(ctx, cookie, userID); err != nil {
		b.logger.Error("Error occurred while adding BOOTH account", "user_id", userID, "error", err)
		b.respondEphemeral(s, i, fmt.Sprintf("BOOTH 계정 등록 실패: %v", err))
		return
	}
	b.logger.Info(fmt.Sprintf("User %d is registering BOOTH account", userID))
	b.respondEphemeral(s, i, "BOOTH 계정 등록 완료")
}

func (b *Bot) handleItemAdd(s *discordgo.Session, i *discordgo.Interaction, userID, channelID int64, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	if err := s.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Flags: discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		b.logger.Error("Failed to defer item_add interaction", "error", err)
		return
	}

	itemNumber := stringOpt(opts, "item_number", "")
	orderNumber := stringOpt(opts, "order_number", "")
	encoding := stringOpt(opts, "intent_encoding", "shift_jis")
	summaryThis := boolOpt(opts, "summary_this", true)
	fbxOnly := boolOpt(opts, "fbx_only", b.defaultFBXOnly)

	var itemName *string
	if raw, ok := opts["item_name"]; ok && raw.StringValue() != "" {
		v := raw.StringValue()
		itemName = &v
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	_, err := b.store.AddBoothItem(ctx, db.AddItemParams{
		DiscordUserID:    userID,
		DiscordChannelID: channelID,
		ItemNumber:       itemNumber,
		OrderNumber:      orderNumber,
		ItemName:         itemName,
		IntentEncoding:   encoding,
		SummaryThis:      summaryThis,
		FBXOnly:          fbxOnly,
	}, b.orderLookup)
	if err != nil {
		b.logger.Error("Error occurred while adding BOOTH item", "user_id", userID, "item_number", itemNumber, "error", err)
		b.followupEphemeral(s, i, fmt.Sprintf("[%s] 등록 실패: %v", itemNumber, err))
		return
	}

	b.logger.Info(fmt.Sprintf("User %d is adding item %s", userID, itemNumber))
	b.followupEphemeral(s, i, fmt.Sprintf("[%s] 등록 완료", itemNumber))
}

func (b *Bot) handleBoothDel(s *discordgo.Session, i *discordgo.Interaction, userID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := b.store.DelBoothAccount(ctx, userID); err != nil {
		b.logger.Error("Error occurred while removing BOOTH account", "user_id", userID, "error", err)
		b.respondEphemeral(s, i, fmt.Sprintf("BOOTH 계정 삭제 실패: %v", err))
		return
	}
	b.logger.Info(fmt.Sprintf("User %d is removing BOOTH account", userID))
	b.respondEphemeral(s, i, "BOOTH 계정 삭제 완료")
}

func (b *Bot) handleItemDel(s *discordgo.Session, i *discordgo.Interaction, userID int64, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	item := stringOpt(opts, "item", "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := b.store.DelBoothItem(ctx, userID, item); err != nil {
		b.logger.Error("Error occurred while removing BOOTH item", "user_id", userID, "item", item, "error", err)
		b.respondEphemeral(s, i, fmt.Sprintf("[%s] 삭제 실패: %v", item, err))
		return
	}
	b.logger.Info(fmt.Sprintf("User %d is removing item %s", userID, item))
	b.respondEphemeral(s, i, fmt.Sprintf("[%s] 삭제 완료", item))
}

func (b *Bot) handleItemList(s *discordgo.Session, i *discordgo.Interaction, userID, channelID int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	items, err := b.store.ListBoothItems(ctx, userID, channelID)
	if err != nil {
		b.logger.Error("Error occurred while listing BOOTH items", "user_id", userID, "error", err)
		b.respondEphemeral(s, i, fmt.Sprintf("아이템 목록 불러오기 실패: %v", err))
		return
	}
	if len(items) == 0 {
		b.logger.Info(fmt.Sprintf("User %d has no item", userID))
		b.respondEphemeral(s, i, "등록된 아이템이 없습니다")
		return
	}

	var lines []string
	for _, it := range items {
		lines = append(lines, " - "+it)
	}
	b.logger.Info(fmt.Sprintf("User %d is checking item list", userID))
	b.respondEphemeral(s, i, "# 등록된 아이템 목록\n"+strings.Join(lines, "\n"))
}

func (b *Bot) handleNotiUpdate(s *discordgo.Session, i *discordgo.Interaction, userID, channelID int64, opts map[string]*discordgo.ApplicationCommandInteractionDataOption) {
	itemNumber := stringOpt(opts, "item_number", "")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if _, err := b.store.UpdateDiscordNotiChannel(ctx, userID, channelID, itemNumber); err != nil {
		b.logger.Error("Error occurred while setting update notification channel", "user_id", userID, "error", err)
		b.respondEphemeral(s, i, fmt.Sprintf("업데이트 알림 채널 설정 실패: %v", err))
		return
	}
	b.logger.Info(fmt.Sprintf("User %d is setting update notification channel", userID))
	b.respondEphemeral(s, i, "업데이트 알림 채널 설정 완료")
}

func (b *Bot) respondEphemeral(s *discordgo.Session, i *discordgo.Interaction, content string) {
	if err := s.InteractionRespond(i, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	}); err != nil {
		b.logger.Error("Failed to send interaction response", "error", err)
	}
}

func (b *Bot) followupEphemeral(s *discordgo.Session, i *discordgo.Interaction, content string) {
	if _, err := s.FollowupMessageCreate(i, false, &discordgo.WebhookParams{
		Content: content,
		Flags:   discordgo.MessageFlagsEphemeral,
	}); err != nil {
		b.logger.Error("Failed to send interaction followup", "error", err)
	}
}

// SendUpdateMessage sends an update notification embed directly to the Discord
// channel and classifies errors as permanent (DeliveryRejected) or transient
// (DeliveryFailed).
func (b *Bot) SendUpdateMessage(ctx context.Context, msg UpdateMessage) DeliveryOutcome {
	embed := BuildUpdateEmbed(msg, time.Now().In(b.seoulLoc))
	chID := strconv.FormatInt(msg.ChannelID, 10)

	_, err := b.session.ChannelMessageSendComplex(chID, &discordgo.MessageSend{
		Content: "@here",
		Embeds:  []*discordgo.MessageEmbed{embed},
	}, discordgo.WithContext(ctx))
	if err != nil {
		outcome := ClassifyDiscordError(err)
		b.logger.Error("Discord 업데이트 알림 전송 실패", "channel_id", chID, "outcome", outcome, "error", err)
		return outcome
	}
	return DeliveryDelivered
}

// SendChangelogFile uploads the generated changelog HTML file directly to Discord.
func (b *Bot) SendChangelogFile(ctx context.Context, channelID int64, filePath string) error {
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	chID := strconv.FormatInt(channelID, 10)
	_, err = b.session.ChannelMessageSendComplex(chID, &discordgo.MessageSend{
		Files: []*discordgo.File{
			{
				Name:        filepath.Base(filePath),
				ContentType: "text/html",
				Reader:      f,
			},
		},
	}, discordgo.WithContext(ctx))
	return err
}

// SendErrorMessage tracks consecutive crawl errors per user and sends one
// persistent cookie-expiry alert once errors reach the user's item count.
func (b *Bot) SendErrorMessage(ctx context.Context, channelID, userID int64) error {
	b.errMu.Lock()
	b.errorCounts[userID]++
	count := b.errorCounts[userID]
	_, alreadyNotified := b.notifiedUsers[userID]
	b.errMu.Unlock()

	b.logger.Warn(fmt.Sprintf("Error checking items for user %d. Error count: %d", userID, count))

	itemCount, err := b.store.GetBoothItemCount(ctx, userID)
	if err != nil {
		return err
	}
	if itemCount < 1 {
		itemCount = 1
	}

	if count < itemCount || alreadyNotified {
		return nil
	}

	b.errMu.Lock()
	if _, exists := b.notifiedUsers[userID]; exists {
		b.errMu.Unlock()
		return nil
	}
	b.notifiedUsers[userID] = struct{}{}
	b.errMu.Unlock()

	embed := &discordgo.MessageEmbed{
		Title: "⚠️ BOOTH 아이템 확인 중 오류 발생",
		Description: "등록된 아이템을 확인하는 중 반복적으로 오류가 발생했습니다.\n" +
			"가장 일반적인 원인은 BOOTH 세션 쿠키 만료입니다.\n\n" +
			"문제를 해결하려면 `/booth` 명령어로 쿠키를 재등록해 주세요.",
		Color: colorRed,
	}

	chID := strconv.FormatInt(channelID, 10)
	if _, err := b.session.ChannelMessageSendComplex(chID, &discordgo.MessageSend{
		Content: fmt.Sprintf("<@%d>", userID),
		Embeds:  []*discordgo.MessageEmbed{embed},
	}, discordgo.WithContext(ctx)); err != nil {
		// Allow retrying the persistent alert if sending failed.
		b.errMu.Lock()
		delete(b.notifiedUsers, userID)
		b.errMu.Unlock()
		return err
	}

	b.logger.Info(fmt.Sprintf("Sent persistent error notification to user %d", userID))
	return nil
}

// ResetErrorCount clears accumulated crawl errors for a user after a successful check.
func (b *Bot) ResetErrorCount(userID int64) {
	b.errMu.Lock()
	_, hadCount := b.errorCounts[userID]
	_, hadNotified := b.notifiedUsers[userID]
	delete(b.errorCounts, userID)
	delete(b.notifiedUsers, userID)
	b.errMu.Unlock()

	if hadCount || hadNotified {
		b.logger.Info(fmt.Sprintf("Reset error state for user %d", userID))
	}
}

// BuildUpdateEmbed constructs the Discord embed for a new/updated BOOTH item,
// enforcing Discord's 256-rune title and 1024-rune field limits.
func BuildUpdateEmbed(msg UpdateMessage, now time.Time) *discordgo.MessageEmbed {
	description := "# 새 아이템 등록!"
	if msg.LocalVersionList != "" {
		description = "# 업데이트 발견!"
	}
	if msg.ChangelogShow && msg.S3ObjectURL != "" {
		description = fmt.Sprintf("%s \n ## [변경사항 보기](%s)", description, msg.S3ObjectURL)
	}

	embed := &discordgo.MessageEmbed{
		Title:       ClipTitle(msg.Name, EmbedTitleLimit),
		Description: description,
		URL:         msg.URL,
		Color:       colorBlurple,
		Timestamp:   now.Format(time.RFC3339),
		Thumbnail:   &discordgo.MessageEmbedThumbnail{URL: msg.ThumbURL},
		Footer: &discordgo.MessageEmbedFooter{
			Text:    "BOOTH.pm",
			IconURL: boothIconURL,
		},
	}

	if msg.Author != nil && msg.Author.Name != "" && msg.Author.IconURL != "" {
		embed.Author = &discordgo.MessageEmbedAuthor{
			Name:    msg.Author.Name + " ",
			IconURL: msg.Author.IconURL,
		}
	}

	embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
		Name:   "아이템 번호",
		Value:  msg.ItemNumber,
		Inline: false,
	})

	if msg.NumberShow {
		if msg.LocalVersionList != "" {
			embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
				Name:   "LOCAL",
				Value:  ClipField(msg.LocalVersionList, EmbedFieldLimit),
				Inline: true,
			})
		}
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:   "BOOTH",
			Value:  ClipField(msg.DownloadNameList, EmbedFieldLimit),
			Inline: true,
		})
	}

	if msg.Summary != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{
			Name:   "요약",
			Value:  ClipField(msg.Summary, EmbedFieldLimit),
			Inline: false,
		})
	}

	return embed
}

// ClassifyDiscordError maps permanent Discord 4xx errors (except 429) to
// DeliveryRejected and everything else (5xx, 429, network) to DeliveryFailed.
func ClassifyDiscordError(err error) DeliveryOutcome {
	if err == nil {
		return DeliveryDelivered
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil {
		code := restErr.Response.StatusCode
		if code >= 400 && code < 500 && code != 429 {
			return DeliveryRejected
		}
	}
	return DeliveryFailed
}

// ClipTitle clips a title string to at most limit UTF-8 runes.
func ClipTitle(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit])
}

// ClipField trims a newline-separated list at a line boundary so it fits
// Discord's embed field limit, noting how many lines were dropped.
func ClipField(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	lines := strings.Split(text, "\n")
	reserve := utf8.RuneCountInString(fmt.Sprintf("\n… 외 %d개", len(lines)))
	budget := limit - reserve

	var kept []string
	used := 0
	for _, line := range lines {
		cost := utf8.RuneCountInString(line)
		if len(kept) > 0 {
			cost++ // newline separator
		}
		if used+cost > budget {
			break
		}
		kept = append(kept, line)
		used += cost
	}
	dropped := len(lines) - len(kept)
	kept = append(kept, fmt.Sprintf("… 외 %d개", dropped))
	return strings.Join(kept, "\n")
}

func interactionUserID(i *discordgo.Interaction) (int64, error) {
	if i.Member != nil && i.Member.User != nil {
		return strconv.ParseInt(i.Member.User.ID, 10, 64)
	}
	if i.User != nil {
		return strconv.ParseInt(i.User.ID, 10, 64)
	}
	return 0, errors.New("interaction has no user")
}

func optionMap(opts []*discordgo.ApplicationCommandInteractionDataOption) map[string]*discordgo.ApplicationCommandInteractionDataOption {
	m := make(map[string]*discordgo.ApplicationCommandInteractionDataOption, len(opts))
	for _, opt := range opts {
		m[opt.Name] = opt
	}
	return m
}

func stringOpt(opts map[string]*discordgo.ApplicationCommandInteractionDataOption, name, def string) string {
	if opt, ok := opts[name]; ok {
		return opt.StringValue()
	}
	return def
}

func boolOpt(opts map[string]*discordgo.ApplicationCommandInteractionDataOption, name string, def bool) bool {
	if opt, ok := opts[name]; ok {
		return opt.BoolValue()
	}
	return def
}
