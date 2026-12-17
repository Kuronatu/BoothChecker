package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Kuronatu/BoothChecker/internal/config"
)

// OrderLookup resolves a BOOTH product's order/gift ID using the user's session cookie.
type OrderLookup interface {
	GetBoothOrderInfo(ctx context.Context, itemNumber string, sessionCookie string) (isGift bool, orderNumber string, err error)
}

type BoothAccount struct {
	SessionCookie string
	DiscordUserID int64
}

type CheckerItem struct {
	OrderNum         string
	ItemNumber       string
	Name             string
	Encoding         string
	NumberShow       bool
	ChangelogShow    bool
	ArchiveThis      bool
	GiftItem         bool
	SummaryThis      bool
	FBXOnly          bool
	SessionCookie    string
	DiscordUserID    int64
	DiscordChannelID int64
}

type AddItemParams struct {
	DiscordUserID    int64
	DiscordChannelID int64
	ItemNumber       string
	OrderNumber      string
	ItemName         *string
	IntentEncoding   string
	SummaryThis      bool
	FBXOnly          bool
}

type DeleteItemResult struct {
	ItemsDeleted    int64
	ChannelsDeleted int64
}

type Store struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
}

func New(ctx context.Context, cfg config.PostgresConfig, logger *slog.Logger) (*Store, error) {
	return NewWithRetry(ctx, cfg, logger, 5, 2*time.Second)
}

func NewWithRetry(ctx context.Context, cfg config.PostgresConfig, logger *slog.Logger, retries int, delay time.Duration) (*Store, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if retries < 1 {
		retries = 1
	}

	poolCfg, err := pgxpool.ParseConfig(cfg.ConnString())
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}

	var pool *pgxpool.Pool
	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		pool, err = pgxpool.NewWithConfig(ctx, poolCfg)
		if err == nil {
			err = pool.Ping(ctx)
		}
		if err == nil {
			break
		}
		if pool != nil {
			pool.Close()
			pool = nil
		}
		lastErr = err
		if attempt == retries {
			logger.Error("PostgreSQL 연결에 실패했습니다. 설정을 확인해주세요.", "error", err)
			return nil, fmt.Errorf("connect postgres after %d attempts: %w", retries, lastErr)
		}
		logger.Warn(fmt.Sprintf("PostgreSQL 연결 재시도 %d/%d", attempt, retries), "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	store := &Store{pool: pool, logger: logger}
	if err := store.initSchema(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

func (s *Store) initSchema(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin schema tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	stmts := []string{
		`CREATE TABLE IF NOT EXISTS booth_accounts (
			session_cookie TEXT UNIQUE,
			discord_user_id BIGINT PRIMARY KEY
		)`,
		`CREATE TABLE IF NOT EXISTS booth_items (
			booth_order_number TEXT PRIMARY KEY,
			booth_item_number TEXT,
			discord_user_id BIGINT,
			item_name TEXT,
			intent_encoding TEXT,
			download_number_show BOOLEAN,
			changelog_show BOOLEAN,
			archive_this BOOLEAN,
			gift_item BOOLEAN,
			summary_this BOOLEAN,
			fbx_only BOOLEAN,
			FOREIGN KEY(discord_user_id) REFERENCES booth_accounts(discord_user_id)
		)`,
		`CREATE TABLE IF NOT EXISTS discord_noti_channels (
			discord_channel_id BIGINT,
			booth_order_number TEXT,
			UNIQUE(discord_channel_id, booth_order_number),
			FOREIGN KEY(booth_order_number) REFERENCES booth_items(booth_order_number)
		)`,
	}

	for _, stmt := range stmts {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("init schema: %w", err)
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) GetBoothItems(ctx context.Context) ([]CheckerItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT  items.booth_order_number,
				items.booth_item_number,
				items.item_name,
				items.intent_encoding,
				items.download_number_show,
				items.changelog_show,
				items.archive_this,
				items.gift_item,
				items.summary_this,
				items.fbx_only,
				accounts.session_cookie,
				accounts.discord_user_id,
				channels.discord_channel_id
		FROM booth_items items
		INNER JOIN booth_accounts accounts
			ON items.discord_user_id = accounts.discord_user_id
		INNER JOIN discord_noti_channels channels
			ON items.booth_order_number = channels.booth_order_number
	`)
	if err != nil {
		return nil, fmt.Errorf("query booth items: %w", err)
	}
	defer rows.Close()

	var result []CheckerItem
	for rows.Next() {
		var (
			item     CheckerItem
			itemName sql.NullString
			encoding sql.NullString
		)
		if err := rows.Scan(
			&item.OrderNum,
			&item.ItemNumber,
			&itemName,
			&encoding,
			&item.NumberShow,
			&item.ChangelogShow,
			&item.ArchiveThis,
			&item.GiftItem,
			&item.SummaryThis,
			&item.FBXOnly,
			&item.SessionCookie,
			&item.DiscordUserID,
			&item.DiscordChannelID,
		); err != nil {
			return nil, fmt.Errorf("scan booth item: %w", err)
		}
		if itemName.Valid {
			item.Name = itemName.String
		}
		if encoding.Valid && strings.TrimSpace(encoding.String) != "" {
			item.Encoding = encoding.String
		} else {
			item.Encoding = "shift_jis"
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Store) AddBoothAccount(ctx context.Context, sessionCookie string, discordUserID int64) (*BoothAccount, error) {
	var owner int64
	err := s.pool.QueryRow(ctx, `
		SELECT discord_user_id FROM booth_accounts
		WHERE session_cookie = $1
	`, sessionCookie).Scan(&owner)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if err == nil && owner != discordUserID {
		return nil, errors.New("이미 다른 Discord 계정에 등록된 쿠키입니다.")
	}

	existing, err := s.GetBoothAccount(ctx, discordUserID)
	if err != nil {
		return nil, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if existing != nil {
		_, err = tx.Exec(ctx, `
			UPDATE booth_accounts
			SET session_cookie = $1
			WHERE discord_user_id = $2
		`, sessionCookie, discordUserID)
	} else {
		_, err = tx.Exec(ctx, `
			INSERT INTO booth_accounts (session_cookie, discord_user_id)
			VALUES ($1, $2)
		`, sessionCookie, discordUserID)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetBoothAccount(ctx, discordUserID)
}

func (s *Store) AddBoothItem(ctx context.Context, p AddItemParams, lookup OrderLookup) (string, error) {
	account, err := s.GetBoothAccount(ctx, p.DiscordUserID)
	if err != nil {
		return "", err
	}
	dup, err := s.IsItemDuplicate(ctx, p.ItemNumber, p.DiscordUserID)
	if err != nil {
		return "", err
	}
	if dup {
		return "", errors.New("이미 등록된 아이템입니다.")
	}
	if account == nil {
		return "", errors.New("BOOTH 계정이 등록되어 있지 않습니다.")
	}

	var (
		isGift      bool
		orderNumber string
	)
	if strings.TrimSpace(p.OrderNumber) != "" {
		isGift = false
		orderNumber = strings.TrimSpace(p.OrderNumber)
	} else {
		if lookup == nil {
			return "", errors.New("주문 번호 조회기가 설정되어 있지 않습니다.")
		}
		isGift, orderNumber, err = lookup.GetBoothOrderInfo(ctx, p.ItemNumber, account.SessionCookie)
		if err != nil {
			return "", err
		}
	}

	encoding := strings.TrimSpace(p.IntentEncoding)
	if encoding == "" {
		encoding = "shift_jis"
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO booth_items (
			booth_order_number,
			booth_item_number,
			discord_user_id,
			item_name,
			intent_encoding,
			download_number_show,
			changelog_show,
			archive_this,
			gift_item,
			summary_this,
			fbx_only
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
	`,
		orderNumber,
		p.ItemNumber,
		p.DiscordUserID,
		p.ItemName,
		encoding,
		true,  // download_number_show
		true,  // changelog_show
		false, // archive_this
		isGift,
		p.SummaryThis,
		p.FBXOnly,
	)
	if err != nil {
		if isIntegrityViolation(err) {
			return "", fmt.Errorf("아이템 등록 중 충돌이 발생했습니다: %w", err)
		}
		return "", err
	}

	if _, err := insertNotiChannelTx(ctx, tx, p.DiscordChannelID, orderNumber); err != nil {
		if isIntegrityViolation(err) {
			return "", fmt.Errorf("아이템 등록 중 충돌이 발생했습니다: %w", err)
		}
		return "", err
	}

	if err := tx.Commit(ctx); err != nil {
		return "", err
	}
	return orderNumber, nil
}

func (s *Store) DelBoothAccount(ctx context.Context, discordUserID int64) (int64, error) {
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM booth_items
			WHERE discord_user_id = $1
		)
	`, discordUserID).Scan(&exists); err != nil {
		return 0, err
	}
	if exists {
		return 0, errors.New("BOOTH 아이템이 등록되어 있습니다. 먼저 아이템을 삭제해주세요.")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `DELETE FROM booth_accounts WHERE discord_user_id = $1`, discordUserID)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) DelBoothItem(ctx context.Context, discordUserID int64, itemNumber string) (DeleteItemResult, error) {
	account, err := s.GetBoothAccount(ctx, discordUserID)
	if err != nil {
		return DeleteItemResult{}, err
	}
	if account == nil {
		return DeleteItemResult{}, errors.New("BOOTH 계정이 등록되어 있지 않습니다.")
	}

	var orderNumber string
	err = s.pool.QueryRow(ctx, `
		SELECT booth_order_number FROM booth_items
		WHERE booth_item_number = $1 AND discord_user_id = $2
	`, itemNumber, discordUserID).Scan(&orderNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		return DeleteItemResult{}, fmt.Errorf("Item %s not found for user %d", itemNumber, discordUserID)
	}
	if err != nil {
		return DeleteItemResult{}, err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return DeleteItemResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	chTag, err := tx.Exec(ctx, `DELETE FROM discord_noti_channels WHERE booth_order_number = $1`, orderNumber)
	if err != nil {
		return DeleteItemResult{}, err
	}
	itemTag, err := tx.Exec(ctx, `
		DELETE FROM booth_items
		WHERE booth_item_number = $1 AND discord_user_id = $2
	`, itemNumber, discordUserID)
	if err != nil {
		return DeleteItemResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return DeleteItemResult{}, err
	}

	return DeleteItemResult{
		ItemsDeleted:    itemTag.RowsAffected(),
		ChannelsDeleted: chTag.RowsAffected(),
	}, nil
}

func (s *Store) GetBoothAccount(ctx context.Context, discordUserID int64) (*BoothAccount, error) {
	var acc BoothAccount
	err := s.pool.QueryRow(ctx, `
		SELECT session_cookie, discord_user_id
		FROM booth_accounts
		WHERE discord_user_id = $1
	`, discordUserID).Scan(&acc.SessionCookie, &acc.DiscordUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acc, nil
}

func (s *Store) IsItemDuplicate(ctx context.Context, itemNumber string, discordUserID int64) (bool, error) {
	var one int
	err := s.pool.QueryRow(ctx, `
		SELECT 1 FROM booth_items
		WHERE booth_item_number = $1 AND discord_user_id = $2
	`, itemNumber, discordUserID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) ListBoothItems(ctx context.Context, discordUserID, discordChannelID int64) ([]string, error) {
	account, err := s.GetBoothAccount(ctx, discordUserID)
	if err != nil {
		return nil, err
	}
	if account == nil {
		return nil, errors.New("BOOTH 계정이 등록되어 있지 않습니다.")
	}

	rows, err := s.pool.Query(ctx, `
		SELECT bi.booth_item_number
		FROM booth_items bi
		JOIN discord_noti_channels dnc
			ON bi.booth_order_number = dnc.booth_order_number
		WHERE bi.discord_user_id = $1
			AND dnc.discord_channel_id = $2
	`, discordUserID, discordChannelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []string
	for rows.Next() {
		var num string
		if err := rows.Scan(&num); err != nil {
			return nil, err
		}
		items = append(items, num)
	}
	return items, rows.Err()
}

func (s *Store) UpdateDiscordNotiChannel(ctx context.Context, discordUserID, discordChannelID int64, itemNumber string) (int64, error) {
	orderNumber, err := s.GetBoothOrderNumber(ctx, itemNumber, discordUserID)
	if err != nil {
		return 0, err
	}
	if orderNumber == "" {
		return 0, errors.New("Item not found")
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE discord_noti_channels
		SET discord_channel_id = $1
		WHERE booth_order_number = $2
	`, discordChannelID, orderNumber)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func (s *Store) GetBoothOrderNumber(ctx context.Context, itemNumber string, discordUserID int64) (string, error) {
	var orderNumber string
	err := s.pool.QueryRow(ctx, `
		SELECT booth_order_number FROM booth_items
		WHERE booth_item_number = $1 AND discord_user_id = $2
	`, itemNumber, discordUserID).Scan(&orderNumber)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return orderNumber, nil
}

func (s *Store) GetBoothItemCount(ctx context.Context, discordUserID int64) (int, error) {
	var count int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM booth_items
		WHERE discord_user_id = $1
	`, discordUserID).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func insertNotiChannelTx(ctx context.Context, tx pgx.Tx, channelID int64, orderNumber string) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `
		SELECT 1 FROM discord_noti_channels
		WHERE discord_channel_id = $1 AND booth_order_number = $2
	`, channelID, orderNumber).Scan(&one)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO discord_noti_channels (discord_channel_id, booth_order_number)
		VALUES ($1, $2)
	`, channelID, orderNumber)
	if err != nil {
		return false, err
	}
	return true, nil
}

func isIntegrityViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "23")
	}
	return false
}
