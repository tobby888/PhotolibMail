package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
)

var (
	errNotFound         = errors.New("resource not found")
	errConflict         = errors.New("resource conflict")
	errDuplicateKey     = errors.New("duplicate resource")
	errProviderLimit    = errors.New("provider limit reached")
	errClientLimit      = errors.New("client limit reached")
)

const (
	maxProviders = 20
	maxClients   = 50
)

type mailProviderRecord struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	Driver          string     `json:"driver"`
	Host            string     `json:"host"`
	Port            int        `json:"port"`
	Username        string     `json:"username"`
	PasswordSecret  string     `json:"-"`
	FromAddress     string     `json:"fromAddress"`
	FromName        string     `json:"fromName"`
	ReplyTo         string     `json:"replyTo"`
	CCAddresses     []string   `json:"ccAddresses"`
	Security        string     `json:"security"`
	Enabled         bool       `json:"enabled"`
	SortOrder       int        `json:"sortOrder"`
	RateLimitPerMin int        `json:"rateLimitPerMin"`
	LastSuccessAt   *time.Time `json:"lastSuccessAt,omitempty"`
	LastFailureAt   *time.Time `json:"lastFailureAt,omitempty"`
	LastError       string     `json:"lastError,omitempty"`
	CreatedAt       time.Time  `json:"createdAt"`
	UpdatedAt       time.Time  `json:"updatedAt"`
}

func (p mailProviderRecord) sender() string {
	if strings.TrimSpace(p.FromAddress) != "" {
		return strings.TrimSpace(p.FromAddress)
	}
	return strings.TrimSpace(p.Username)
}

type apiClientRecord struct {
	ID               int64      `json:"id"`
	Name             string     `json:"name"`
	ClientCode       string     `json:"clientCode"`
	Description      string     `json:"description"`
	TokenHash        string     `json:"-"`
	TokenPrefix      string     `json:"tokenPrefix"`
	AllowedTemplates []string   `json:"allowedTemplates"`
	Enabled          bool       `json:"enabled"`
	LastUsedAt       *time.Time `json:"lastUsedAt,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type composeBatchRecord struct {
	ID             int64      `json:"id"`
	SenderUserID   string     `json:"senderUserId"`
	SenderUserName string     `json:"senderUserName"`
	Subject        string     `json:"subject"`
	BodyHTML       string     `json:"bodyHtml"`
	WrapLayout     bool       `json:"wrapLayout"`
	TotalCount     int        `json:"totalCount"`
	SentCount      int        `json:"sentCount"`
	FailedCount    int        `json:"failedCount"`
	CanceledCount  int        `json:"canceledCount"`
	Status         string     `json:"status"` // SCHEDULED, RUNNING, COMPLETED, CANCELED
	ScheduledAt    *time.Time `json:"scheduledAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`
}

const (
	msgStatusPending  = "PENDING"
	msgStatusSending  = "SENDING"
	msgStatusSent     = "SENT"
	msgStatusFailed   = "FAILED"
	msgStatusCanceled = "CANCELED"

	batchStatusScheduled = "SCHEDULED"
	batchStatusRunning   = "RUNNING"
	batchStatusCompleted = "COMPLETED"
	batchStatusCanceled  = "CANCELED"
)

// deriveBatchStatus maps message counters to a batch status. A batch whose
// scheduled time is still in the future and has nothing delivered yet is
// SCHEDULED; once nothing is pending it is COMPLETED, or CANCELED when every
// message was canceled before delivery.
func deriveBatchStatus(sent, failed, canceled, pending int, scheduledAt *time.Time, now time.Time) string {
	if pending > 0 {
		if scheduledAt != nil && scheduledAt.After(now) && sent == 0 && failed == 0 {
			return batchStatusScheduled
		}
		return batchStatusRunning
	}
	if canceled > 0 && sent == 0 && failed == 0 {
		return batchStatusCanceled
	}
	return batchStatusCompleted
}

type mailMessageRecord struct {
	ID               int64      `json:"id"`
	BatchID          *int64     `json:"batchId,omitempty"`
	IdempotencyKey   string     `json:"idempotencyKey,omitempty"`
	SourceApp        string     `json:"sourceApp"`
	SenderUserID     string     `json:"senderUserId,omitempty"`
	SenderUserName   string     `json:"senderUserName,omitempty"`
	TemplateCode     string     `json:"templateCode,omitempty"`
	RecipientEmail   string     `json:"recipientEmail"`
	RecipientName    string     `json:"recipientName,omitempty"`
	FromName         string     `json:"fromName,omitempty"`
	Subject          string     `json:"subject"`
	HTMLBody         string     `json:"htmlBody,omitempty"`
	PlainText        string     `json:"plainText,omitempty"`
	InlineImagesJSON string     `json:"-"`
	Status           string     `json:"status"`
	Priority         int        `json:"priority"`
	ProviderID       *int64     `json:"providerId,omitempty"`
	ProviderName     string     `json:"providerName,omitempty"`
	FromAddress      string     `json:"fromAddress,omitempty"`
	Attempts         int        `json:"attempts"`
	MaxAttempts      int        `json:"maxAttempts"`
	NextAttemptAt    *time.Time `json:"nextAttemptAt,omitempty"`
	ErrorMessage     string     `json:"errorMessage,omitempty"`
	ScheduledAt      *time.Time `json:"scheduledAt,omitempty"`
	CreatedAt        time.Time  `json:"createdAt"`
	SentAt           *time.Time `json:"sentAt,omitempty"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type messageFilter struct {
	Status       string
	SourceApp    string
	SenderUserID string
	BatchID      *int64
	Keyword      string
	Page         int
	PageSize     int
}

type messagePage struct {
	Items    []mailMessageRecord `json:"items"`
	Total    int64               `json:"total"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"pageSize"`
}

type attachmentSettingRecord struct {
	TTLMinutes    int        `json:"ttlMinutes"`
	MaxFileMB     int        `json:"maxFileMb"`
	UpdatedBy     string     `json:"updatedBy,omitempty"`
	UpdatedByName string     `json:"updatedByName,omitempty"`
	UpdatedAt     *time.Time `json:"updatedAt,omitempty"`
}

type attachmentRecord struct {
	ID               int64     `json:"id"`
	ObjectKey        string    `json:"objectKey"`
	FileName         string    `json:"fileName"`
	ContentType      string    `json:"contentType"`
	SizeBytes        int64     `json:"sizeBytes"`
	SHA256           string    `json:"sha256"`
	UploaderUserID   string    `json:"uploaderUserId"`
	UploaderUserName string    `json:"uploaderUserName"`
	TTLMinutes       int       `json:"ttlMinutes"`
	ExpiresAt        time.Time `json:"expiresAt"`
	CreatedAt        time.Time `json:"createdAt"`
}

type mailStore interface {
	Ping(ctx context.Context) error
	Close() error

	// Providers
	ListProviders(ctx context.Context) ([]mailProviderRecord, error)
	ListEnabledProviders(ctx context.Context) ([]mailProviderRecord, error)
	CountEnabledProviders(ctx context.Context) (int64, error)
	GetProvider(ctx context.Context, id int64) (mailProviderRecord, error)
	CreateProvider(ctx context.Context, p mailProviderRecord) (mailProviderRecord, error)
	UpdateProvider(ctx context.Context, p mailProviderRecord, updateSecret bool) (mailProviderRecord, error)
	DeleteProvider(ctx context.Context, id int64) error
	ReorderProviders(ctx context.Context, ids []int64) ([]mailProviderRecord, error)
	RecordProviderSuccess(ctx context.Context, id int64, at time.Time) error
	RecordProviderFailure(ctx context.Context, id int64, at time.Time, errMsg string) error

	// Templates
	GetTemplate(ctx context.Context, code string) (storedTemplate, bool, error)
	ListTemplates(ctx context.Context) (map[string]storedTemplate, error)
	SaveTemplate(ctx context.Context, code, subject, body string, expectedVersion int, userID, userName string) (storedTemplate, error)
	ResetTemplate(ctx context.Context, code string) error

	// API Clients
	ListClients(ctx context.Context) ([]apiClientRecord, error)
	GetClient(ctx context.Context, id int64) (apiClientRecord, error)
	FindClientByTokenHash(ctx context.Context, tokenHash string) (apiClientRecord, bool, error)
	CreateClient(ctx context.Context, c apiClientRecord) (apiClientRecord, error)
	UpdateClient(ctx context.Context, c apiClientRecord) (apiClientRecord, error)
	RotateClientToken(ctx context.Context, id int64, tokenHash, tokenPrefix string) (apiClientRecord, error)
	DeleteClient(ctx context.Context, id int64) error
	TouchClientLastUsed(ctx context.Context, id int64, at time.Time) error

	// Batches & Messages
	CreateBatch(ctx context.Context, b composeBatchRecord) (composeBatchRecord, error)
	ListBatches(ctx context.Context, senderUserID string, limit int) ([]composeBatchRecord, error)
	GetBatch(ctx context.Context, id int64) (composeBatchRecord, error)
	RefreshBatchProgress(ctx context.Context, batchID int64) (composeBatchRecord, error)

	FindMessageByIdempotencyKey(ctx context.Context, key string) (mailMessageRecord, bool, error)
	InsertMessage(ctx context.Context, m mailMessageRecord) (mailMessageRecord, error)
	GetMessage(ctx context.Context, id int64) (mailMessageRecord, error)
	ListMessages(ctx context.Context, filter messageFilter) (messagePage, error)
	ClaimPendingMessages(ctx context.Context, now time.Time, limit int) ([]mailMessageRecord, error)
	MarkMessageSent(ctx context.Context, id int64, res deliveryResult, sentAt time.Time, clearContent bool) error
	MarkMessageFailedOrRetry(ctx context.Context, id int64, errMsg string, retryAt *time.Time) error
	RequeueMessage(ctx context.Context, id int64) (mailMessageRecord, error)
	RequeueFailedBatchMessages(ctx context.Context, batchID int64) (int, error)
	RecoverInterruptedMessages(ctx context.Context, reason string) (int64, error)
	// Scheduled sending: only PENDING (not yet claimed by the worker) messages can be canceled.
	CancelPendingMessage(ctx context.Context, id int64, reason string) (mailMessageRecord, error)
	CancelPendingBatchMessages(ctx context.Context, batchID int64, reason string) (int, error)

	// Attachment Settings & Records
	GetAttachmentSetting(ctx context.Context) (attachmentSettingRecord, bool, error)
	SaveAttachmentSetting(ctx context.Context, ttlMinutes, maxFileMB int, userID, userName string) (attachmentSettingRecord, error)
	CreateAttachment(ctx context.Context, rec attachmentRecord) (attachmentRecord, error)
	GetAttachment(ctx context.Context, id int64) (attachmentRecord, error)
	GetAttachmentsByIDs(ctx context.Context, ids []int64) ([]attachmentRecord, error)
	ListAttachments(ctx context.Context, uploaderUserID string, limit int) ([]attachmentRecord, error)
	UpdateAttachmentExpiry(ctx context.Context, id int64, ttlMinutes int, expiresAt time.Time) (attachmentRecord, error)
	DeleteAttachment(ctx context.Context, id int64) error

	// Personal address book
	contactStore

	// Compose drafts (content stored in OSS)
	draftStore
}

var mysqlSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS pmail_provider (
		id BIGINT NOT NULL AUTO_INCREMENT,
		name VARCHAR(100) NOT NULL,
		driver VARCHAR(32) NOT NULL DEFAULT 'SMTP',
		host VARCHAR(255) NOT NULL,
		port INT NOT NULL,
		username VARCHAR(255) NOT NULL,
		password_secret TEXT NOT NULL,
		from_address VARCHAR(255) NULL,
		from_name VARCHAR(100) NULL,
		reply_to VARCHAR(255) NULL,
		cc_addresses TEXT NULL,
		security VARCHAR(16) NOT NULL,
		enabled TINYINT(1) NOT NULL DEFAULT 1,
		sort_order INT NOT NULL DEFAULT 0,
		rate_limit_per_min INT NOT NULL DEFAULT 0,
		last_success_at DATETIME NULL,
		last_failure_at DATETIME NULL,
		last_error VARCHAR(500) NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		KEY idx_pmail_provider_order (enabled, sort_order, id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_template (
		code VARCHAR(64) NOT NULL,
		subject VARCHAR(200) NOT NULL,
		html_body MEDIUMTEXT NOT NULL,
		updated_by VARCHAR(64) NULL,
		updated_by_name VARCHAR(100) NULL,
		updated_at DATETIME NOT NULL,
		version INT NOT NULL DEFAULT 1,
		PRIMARY KEY (code)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_client (
		id BIGINT NOT NULL AUTO_INCREMENT,
		name VARCHAR(100) NOT NULL,
		client_code VARCHAR(64) NOT NULL,
		description VARCHAR(255) NULL,
		token_hash CHAR(64) NOT NULL,
		token_prefix VARCHAR(16) NOT NULL,
		allowed_templates TEXT NULL,
		enabled TINYINT(1) NOT NULL DEFAULT 1,
		last_used_at DATETIME NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		UNIQUE KEY uk_pmail_client_code (client_code),
		UNIQUE KEY uk_pmail_client_token (token_hash)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_batch (
		id BIGINT NOT NULL AUTO_INCREMENT,
		sender_user_id VARCHAR(64) NOT NULL,
		sender_user_name VARCHAR(100) NOT NULL,
		subject VARCHAR(255) NOT NULL,
		body_html MEDIUMTEXT NOT NULL,
		wrap_layout TINYINT(1) NOT NULL DEFAULT 1,
		total_count INT NOT NULL DEFAULT 0,
		sent_count INT NOT NULL DEFAULT 0,
		failed_count INT NOT NULL DEFAULT 0,
		status VARCHAR(16) NOT NULL,
		created_at DATETIME NOT NULL,
		finished_at DATETIME NULL,
		PRIMARY KEY (id),
		KEY idx_pmail_batch_sender (sender_user_id, id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_message (
		id BIGINT NOT NULL AUTO_INCREMENT,
		batch_id BIGINT NULL,
		idempotency_key VARCHAR(128) NULL,
		source_app VARCHAR(64) NOT NULL,
		sender_user_id VARCHAR(64) NULL,
		sender_user_name VARCHAR(100) NULL,
		template_code VARCHAR(64) NULL,
		recipient_email VARCHAR(255) NOT NULL,
		recipient_name VARCHAR(100) NULL,
		from_name VARCHAR(100) NULL,
		subject VARCHAR(255) NOT NULL,
		html_body MEDIUMTEXT NULL,
		plain_text MEDIUMTEXT NULL,
		inline_images_json LONGTEXT NULL,
		status VARCHAR(16) NOT NULL,
		priority INT NOT NULL DEFAULT 5,
		provider_id BIGINT NULL,
		provider_name VARCHAR(100) NULL,
		from_address VARCHAR(255) NULL,
		attempts INT NOT NULL DEFAULT 0,
		max_attempts INT NOT NULL DEFAULT 3,
		next_attempt_at DATETIME NULL,
		error_message VARCHAR(1000) NULL,
		created_at DATETIME NOT NULL,
		sent_at DATETIME NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		UNIQUE KEY uk_pmail_msg_idem (idempotency_key),
		KEY idx_pmail_msg_queue (status, next_attempt_at, priority, id),
		KEY idx_pmail_msg_batch (batch_id, id),
		KEY idx_pmail_msg_sender (sender_user_id, id),
		KEY idx_pmail_msg_created (created_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_setting (
		id TINYINT NOT NULL,
		attachment_ttl_minutes INT NOT NULL DEFAULT 1440,
		max_attachment_mb INT NOT NULL DEFAULT 50,
		updated_by VARCHAR(64) NULL,
		updated_by_name VARCHAR(100) NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,

	`CREATE TABLE IF NOT EXISTS pmail_attachment (
		id BIGINT NOT NULL AUTO_INCREMENT,
		object_key VARCHAR(512) NOT NULL,
		file_name VARCHAR(255) NOT NULL,
		content_type VARCHAR(128) NOT NULL,
		size_bytes BIGINT NOT NULL,
		sha256 CHAR(64) NOT NULL,
		uploader_user_id VARCHAR(64) NOT NULL,
		uploader_user_name VARCHAR(100) NOT NULL,
		ttl_minutes INT NOT NULL,
		expires_at DATETIME NOT NULL,
		created_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		UNIQUE KEY uk_pmail_att_key (object_key),
		KEY idx_pmail_att_uploader (uploader_user_id, id),
		KEY idx_pmail_att_created (created_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`,
}

type mysqlStore struct {
	db *sql.DB
}

func openMySQLStore(ctx context.Context, dsn string) (*mysqlStore, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("缺少 MySQL 配置：请设置 MAIL_DB_DSN 或 MAIL_DB_HOST/NAME/USER/PASSWORD")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, fmt.Errorf("初始化 MySQL 连接失败：%w", err)
	}
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(6)
	db.SetConnMaxLifetime(5 * time.Minute)
	db.SetConnMaxIdleTime(2 * time.Minute)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("无法连接到 MySQL 数据库：%w", err)
	}
	s := &mysqlStore{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// mysqlColumnMigration adds a column to a table created by an earlier release.
// MySQL 8 has no "ADD COLUMN IF NOT EXISTS", so presence is checked first.
type mysqlColumnMigration struct {
	Table      string
	Column     string
	Definition string
}

var mysqlColumnMigrations = []mysqlColumnMigration{
	{Table: "pmail_message", Column: "scheduled_at", Definition: "DATETIME NULL AFTER error_message"},
	{Table: "pmail_batch", Column: "scheduled_at", Definition: "DATETIME NULL AFTER status"},
	{Table: "pmail_batch", Column: "canceled_count", Definition: "INT NOT NULL DEFAULT 0 AFTER failed_count"},
}

func (s *mysqlStore) migrate(ctx context.Context) error {
	for _, stmt := range mysqlSchemaDDL {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("初始化 MySQL 表结构失败：%w", err)
		}
	}
	for _, m := range mysqlColumnMigrations {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.COLUMNS
			WHERE TABLE_SCHEMA=DATABASE() AND TABLE_NAME=? AND COLUMN_NAME=?`, m.Table, m.Column).Scan(&n); err != nil {
			return fmt.Errorf("检查 MySQL 表结构失败：%w", err)
		}
		if n > 0 {
			continue
		}
		if _, err := s.db.ExecContext(ctx, "ALTER TABLE "+m.Table+" ADD COLUMN "+m.Column+" "+m.Definition); err != nil {
			return fmt.Errorf("升级 MySQL 表结构失败（%s.%s）：%w", m.Table, m.Column, err)
		}
	}
	return nil
}

func (s *mysqlStore) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

func (s *mysqlStore) Close() error {
	return s.db.Close()
}

func isMySQLDuplicate(err error) bool {
	var me *mysqlDriver.MySQLError
	return errors.As(err, &me) && me.Number == 1062
}

func joinLines(items []string) sql.NullString {
	if len(items) == 0 {
		return sql.NullString{}
	}
	return sql.NullString{String: strings.Join(items, "\n"), Valid: true}
}

func splitLines(raw sql.NullString) []string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return []string{}
	}
	parts := strings.Split(strings.ReplaceAll(raw.String, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func nullableStr(v string) sql.NullString {
	if strings.TrimSpace(v) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: v, Valid: true}
}

func nullableInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func nullableTime(v *time.Time) sql.NullTime {
	if v == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *v, Valid: true}
}

func toTimePtr(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time
	return &t
}

func toInt64Ptr(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

const providerSelectCols = `id, name, driver, host, port, username, password_secret, from_address, from_name,
	reply_to, cc_addresses, security, enabled, sort_order, rate_limit_per_min, last_success_at, last_failure_at,
	last_error, created_at, updated_at`

func scanProvider(scanner interface{ Scan(...any) error }) (mailProviderRecord, error) {
	var p mailProviderRecord
	var fromAddr, fromName, replyTo, cc, lastErr sql.NullString
	var lastSucc, lastFail sql.NullTime
	err := scanner.Scan(
		&p.ID, &p.Name, &p.Driver, &p.Host, &p.Port, &p.Username, &p.PasswordSecret,
		&fromAddr, &fromName, &replyTo, &cc, &p.Security, &p.Enabled, &p.SortOrder,
		&p.RateLimitPerMin, &lastSucc, &lastFail, &lastErr, &p.CreatedAt, &p.UpdatedAt,
	)
	if err != nil {
		return mailProviderRecord{}, err
	}
	p.FromAddress = fromAddr.String
	p.FromName = fromName.String
	p.ReplyTo = replyTo.String
	p.CCAddresses = splitLines(cc)
	p.LastSuccessAt = toTimePtr(lastSucc)
	p.LastFailureAt = toTimePtr(lastFail)
	p.LastError = lastErr.String
	return p, nil
}

func (s *mysqlStore) ListProviders(ctx context.Context) ([]mailProviderRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+providerSelectCols+` FROM pmail_provider ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]mailProviderRecord, 0)
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *mysqlStore) ListEnabledProviders(ctx context.Context) ([]mailProviderRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+providerSelectCols+` FROM pmail_provider WHERE enabled=1 ORDER BY sort_order ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]mailProviderRecord, 0)
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *mysqlStore) CountEnabledProviders(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmail_provider WHERE enabled=1`).Scan(&n)
	return n, err
}

func (s *mysqlStore) GetProvider(ctx context.Context, id int64) (mailProviderRecord, error) {
	p, err := scanProvider(s.db.QueryRowContext(ctx, `SELECT `+providerSelectCols+` FROM pmail_provider WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return mailProviderRecord{}, errNotFound
	}
	return p, err
}

func (s *mysqlStore) CreateProvider(ctx context.Context, p mailProviderRecord) (mailProviderRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mailProviderRecord{}, err
	}
	defer tx.Rollback()

	var count int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmail_provider`).Scan(&count); err != nil {
		return mailProviderRecord{}, err
	}
	if count >= maxProviders {
		return mailProviderRecord{}, errProviderLimit
	}
	var maxOrder int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(sort_order), 0) FROM pmail_provider`).Scan(&maxOrder); err != nil {
		return mailProviderRecord{}, err
	}
	now := time.Now()
	res, err := tx.ExecContext(ctx, `INSERT INTO pmail_provider
		(name, driver, host, port, username, password_secret, from_address, from_name, reply_to, cc_addresses,
		 security, enabled, sort_order, rate_limit_per_min, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.Driver, p.Host, p.Port, p.Username, p.PasswordSecret,
		nullableStr(p.FromAddress), nullableStr(p.FromName), nullableStr(p.ReplyTo), joinLines(p.CCAddresses),
		p.Security, p.Enabled, maxOrder+1, p.RateLimitPerMin, now, now,
	)
	if err != nil {
		return mailProviderRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return mailProviderRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return mailProviderRecord{}, err
	}
	return s.GetProvider(ctx, id)
}

func (s *mysqlStore) UpdateProvider(ctx context.Context, p mailProviderRecord, updateSecret bool) (mailProviderRecord, error) {
	now := time.Now()
	var res sql.Result
	var err error
	if updateSecret {
		res, err = s.db.ExecContext(ctx, `UPDATE pmail_provider SET
			name=?, driver=?, host=?, port=?, username=?, password_secret=?, from_address=?, from_name=?,
			reply_to=?, cc_addresses=?, security=?, enabled=?, rate_limit_per_min=?, updated_at=?
			WHERE id=?`,
			p.Name, p.Driver, p.Host, p.Port, p.Username, p.PasswordSecret,
			nullableStr(p.FromAddress), nullableStr(p.FromName), nullableStr(p.ReplyTo), joinLines(p.CCAddresses),
			p.Security, p.Enabled, p.RateLimitPerMin, now, p.ID,
		)
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE pmail_provider SET
			name=?, driver=?, host=?, port=?, username=?, from_address=?, from_name=?,
			reply_to=?, cc_addresses=?, security=?, enabled=?, rate_limit_per_min=?, updated_at=?
			WHERE id=?`,
			p.Name, p.Driver, p.Host, p.Port, p.Username,
			nullableStr(p.FromAddress), nullableStr(p.FromName), nullableStr(p.ReplyTo), joinLines(p.CCAddresses),
			p.Security, p.Enabled, p.RateLimitPerMin, now, p.ID,
		)
	}
	if err != nil {
		return mailProviderRecord{}, err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		if _, gerr := s.GetProvider(ctx, p.ID); errors.Is(gerr, errNotFound) {
			return mailProviderRecord{}, errNotFound
		}
	}
	return s.GetProvider(ctx, p.ID)
}

func (s *mysqlStore) DeleteProvider(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pmail_provider WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

func (s *mysqlStore) ReorderProviders(ctx context.Context, ids []int64) ([]mailProviderRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM pmail_provider`)
	if err != nil {
		return nil, err
	}
	existing := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		existing[id] = true
	}
	rows.Close()

	if len(ids) != len(existing) {
		return nil, errConflict
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if !existing[id] || seen[id] {
			return nil, errConflict
		}
		seen[id] = true
	}
	now := time.Now()
	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE pmail_provider SET sort_order=?, updated_at=? WHERE id=?`, i+1, now, id); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.ListProviders(ctx)
}

func (s *mysqlStore) RecordProviderSuccess(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_provider SET last_success_at=? WHERE id=?`, at, id)
	return err
}

func (s *mysqlStore) RecordProviderFailure(ctx context.Context, id int64, at time.Time, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_provider SET last_failure_at=?, last_error=? WHERE id=?`, at, errMsg, id)
	return err
}

func (s *mysqlStore) GetTemplate(ctx context.Context, code string) (storedTemplate, bool, error) {
	var t storedTemplate
	var uid, uname sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT code, subject, html_body, updated_by, updated_by_name, updated_at, version FROM pmail_template WHERE code=?`, code).
		Scan(&t.Code, &t.Subject, &t.HTML, &uid, &uname, &t.UpdatedAt, &t.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return storedTemplate{}, false, nil
	}
	if err != nil {
		return storedTemplate{}, false, err
	}
	t.Customized = true
	t.UpdatedBy = uid.String
	t.UpdatedByName = uname.String
	return t, true, nil
}

func (s *mysqlStore) ListTemplates(ctx context.Context) (map[string]storedTemplate, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT code, subject, html_body, updated_by, updated_by_name, updated_at, version FROM pmail_template`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]storedTemplate)
	for rows.Next() {
		var t storedTemplate
		var uid, uname sql.NullString
		if err := rows.Scan(&t.Code, &t.Subject, &t.HTML, &uid, &uname, &t.UpdatedAt, &t.Version); err != nil {
			return nil, err
		}
		t.Customized = true
		t.UpdatedBy = uid.String
		t.UpdatedByName = uname.String
		out[t.Code] = t
	}
	return out, rows.Err()
}

func (s *mysqlStore) SaveTemplate(ctx context.Context, code, subject, body string, expectedVersion int, userID, userName string) (storedTemplate, error) {
	now := time.Now()
	if expectedVersion <= 0 {
		_, err := s.db.ExecContext(ctx, `INSERT INTO pmail_template
			(code, subject, html_body, updated_by, updated_by_name, updated_at, version)
			VALUES (?, ?, ?, ?, ?, ?, 1)`,
			code, subject, body, nullableStr(userID), nullableStr(userName), now,
		)
		if err != nil {
			if isMySQLDuplicate(err) {
				return storedTemplate{}, errConflict
			}
			return storedTemplate{}, err
		}
	} else {
		res, err := s.db.ExecContext(ctx, `UPDATE pmail_template SET
			subject=?, html_body=?, updated_by=?, updated_by_name=?, updated_at=?, version=version+1
			WHERE code=? AND version=?`,
			subject, body, nullableStr(userID), nullableStr(userName), now, code, expectedVersion,
		)
		if err != nil {
			return storedTemplate{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return storedTemplate{}, errConflict
		}
	}
	t, _, err := s.GetTemplate(ctx, code)
	return t, err
}

func (s *mysqlStore) ResetTemplate(ctx context.Context, code string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pmail_template WHERE code=?`, code)
	return err
}

const clientSelectCols = `id, name, client_code, description, token_hash, token_prefix, allowed_templates, enabled, last_used_at, created_at, updated_at`

func scanClient(scanner interface{ Scan(...any) error }) (apiClientRecord, error) {
	var c apiClientRecord
	var desc, allowed sql.NullString
	var lastUsed sql.NullTime
	err := scanner.Scan(&c.ID, &c.Name, &c.ClientCode, &desc, &c.TokenHash, &c.TokenPrefix, &allowed, &c.Enabled, &lastUsed, &c.CreatedAt, &c.UpdatedAt)
	if err != nil {
		return apiClientRecord{}, err
	}
	c.Description = desc.String
	c.AllowedTemplates = splitLines(allowed)
	c.LastUsedAt = toTimePtr(lastUsed)
	return c, nil
}

func (s *mysqlStore) ListClients(ctx context.Context) ([]apiClientRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+clientSelectCols+` FROM pmail_client ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]apiClientRecord, 0)
	for rows.Next() {
		c, err := scanClient(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *mysqlStore) GetClient(ctx context.Context, id int64) (apiClientRecord, error) {
	c, err := scanClient(s.db.QueryRowContext(ctx, `SELECT `+clientSelectCols+` FROM pmail_client WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return apiClientRecord{}, errNotFound
	}
	return c, err
}

func (s *mysqlStore) FindClientByTokenHash(ctx context.Context, tokenHash string) (apiClientRecord, bool, error) {
	c, err := scanClient(s.db.QueryRowContext(ctx, `SELECT `+clientSelectCols+` FROM pmail_client WHERE token_hash=?`, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return apiClientRecord{}, false, nil
	}
	if err != nil {
		return apiClientRecord{}, false, err
	}
	return c, true, nil
}

func (s *mysqlStore) CreateClient(ctx context.Context, c apiClientRecord) (apiClientRecord, error) {
	var count int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmail_client`).Scan(&count); err != nil {
		return apiClientRecord{}, err
	}
	if count >= maxClients {
		return apiClientRecord{}, errClientLimit
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_client
		(name, client_code, description, token_hash, token_prefix, allowed_templates, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.Name, c.ClientCode, nullableStr(c.Description), c.TokenHash, c.TokenPrefix,
		joinLines(c.AllowedTemplates), c.Enabled, now, now,
	)
	if err != nil {
		if isMySQLDuplicate(err) {
			return apiClientRecord{}, errDuplicateKey
		}
		return apiClientRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return apiClientRecord{}, err
	}
	return s.GetClient(ctx, id)
}

func (s *mysqlStore) UpdateClient(ctx context.Context, c apiClientRecord) (apiClientRecord, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_client SET name=?, description=?, allowed_templates=?, enabled=?, updated_at=? WHERE id=?`,
		c.Name, nullableStr(c.Description), joinLines(c.AllowedTemplates), c.Enabled, time.Now(), c.ID,
	)
	if err != nil {
		return apiClientRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, gerr := s.GetClient(ctx, c.ID); errors.Is(gerr, errNotFound) {
			return apiClientRecord{}, errNotFound
		}
	}
	return s.GetClient(ctx, c.ID)
}

func (s *mysqlStore) RotateClientToken(ctx context.Context, id int64, tokenHash, tokenPrefix string) (apiClientRecord, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_client SET token_hash=?, token_prefix=?, updated_at=? WHERE id=?`,
		tokenHash, tokenPrefix, time.Now(), id,
	)
	if err != nil {
		return apiClientRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return apiClientRecord{}, errNotFound
	}
	return s.GetClient(ctx, id)
}

func (s *mysqlStore) DeleteClient(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pmail_client WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

func (s *mysqlStore) TouchClientLastUsed(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_client SET last_used_at=? WHERE id=?`, at, id)
	return err
}

const batchSelectCols = `id, sender_user_id, sender_user_name, subject, body_html, wrap_layout,
	total_count, sent_count, failed_count, canceled_count, status, scheduled_at, created_at, finished_at`

func scanBatch(scanner interface{ Scan(...any) error }) (composeBatchRecord, error) {
	var b composeBatchRecord
	var scheduled, finished sql.NullTime
	err := scanner.Scan(&b.ID, &b.SenderUserID, &b.SenderUserName, &b.Subject, &b.BodyHTML, &b.WrapLayout,
		&b.TotalCount, &b.SentCount, &b.FailedCount, &b.CanceledCount, &b.Status, &scheduled, &b.CreatedAt, &finished)
	if err != nil {
		return composeBatchRecord{}, err
	}
	b.ScheduledAt = toTimePtr(scheduled)
	b.FinishedAt = toTimePtr(finished)
	return b, nil
}

func (s *mysqlStore) CreateBatch(ctx context.Context, b composeBatchRecord) (composeBatchRecord, error) {
	now := time.Now()
	status := batchStatusRunning
	if b.ScheduledAt != nil && b.ScheduledAt.After(now) {
		status = batchStatusScheduled
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_batch
		(sender_user_id, sender_user_name, subject, body_html, wrap_layout, total_count, sent_count, failed_count, canceled_count, status, scheduled_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 0, 0, 0, ?, ?, ?)`,
		b.SenderUserID, b.SenderUserName, b.Subject, b.BodyHTML, b.WrapLayout, b.TotalCount, status, nullableTime(b.ScheduledAt), now,
	)
	if err != nil {
		return composeBatchRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return composeBatchRecord{}, err
	}
	return s.GetBatch(ctx, id)
}

func (s *mysqlStore) GetBatch(ctx context.Context, id int64) (composeBatchRecord, error) {
	b, err := scanBatch(s.db.QueryRowContext(ctx, `SELECT `+batchSelectCols+` FROM pmail_batch WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return composeBatchRecord{}, errNotFound
	}
	return b, err
}

func (s *mysqlStore) ListBatches(ctx context.Context, senderUserID string, limit int) ([]composeBatchRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	var rows *sql.Rows
	var err error
	if senderUserID != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+batchSelectCols+`
			FROM pmail_batch WHERE sender_user_id=? ORDER BY id DESC LIMIT ?`, senderUserID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+batchSelectCols+`
			FROM pmail_batch ORDER BY id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]composeBatchRecord, 0)
	for rows.Next() {
		b, err := scanBatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *mysqlStore) RefreshBatchProgress(ctx context.Context, batchID int64) (composeBatchRecord, error) {
	var total, sent, failed, canceled, pending int
	err := s.db.QueryRowContext(ctx, `SELECT
		COUNT(*),
		COALESCE(SUM(CASE WHEN status='SENT' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status='FAILED' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status='CANCELED' THEN 1 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN status IN ('PENDING','SENDING') THEN 1 ELSE 0 END), 0)
		FROM pmail_message WHERE batch_id=?`, batchID).Scan(&total, &sent, &failed, &canceled, &pending)
	if err != nil {
		return composeBatchRecord{}, err
	}
	var scheduled sql.NullTime
	if err := s.db.QueryRowContext(ctx, `SELECT scheduled_at FROM pmail_batch WHERE id=?`, batchID).Scan(&scheduled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return composeBatchRecord{}, errNotFound
		}
		return composeBatchRecord{}, err
	}
	now := time.Now()
	status := deriveBatchStatus(sent, failed, canceled, pending, toTimePtr(scheduled), now)
	var finishedAt sql.NullTime
	if pending == 0 {
		finishedAt = sql.NullTime{Time: now, Valid: true}
	}
	_, err = s.db.ExecContext(ctx, `UPDATE pmail_batch SET total_count=?, sent_count=?, failed_count=?, canceled_count=?, status=?, finished_at=? WHERE id=?`,
		total, sent, failed, canceled, status, finishedAt, batchID)
	if err != nil {
		return composeBatchRecord{}, err
	}
	return s.GetBatch(ctx, batchID)
}

const msgSelectCols = `id, batch_id, idempotency_key, source_app, sender_user_id, sender_user_name, template_code,
	recipient_email, recipient_name, from_name, subject, html_body, plain_text, inline_images_json,
	status, priority, provider_id, provider_name, from_address, attempts, max_attempts, next_attempt_at,
	error_message, scheduled_at, created_at, sent_at, updated_at`

func scanMessage(scanner interface{ Scan(...any) error }) (mailMessageRecord, error) {
	var m mailMessageRecord
	var batchID, providerID sql.NullInt64
	var idem, senderID, senderName, tmplCode, rcptName, fromName, htmlBody, plainText, inlineJSON, provName, fromAddr, errMsg sql.NullString
	var nextAt, scheduledAt, sentAt sql.NullTime
	err := scanner.Scan(
		&m.ID, &batchID, &idem, &m.SourceApp, &senderID, &senderName, &tmplCode,
		&m.RecipientEmail, &rcptName, &fromName, &m.Subject, &htmlBody, &plainText, &inlineJSON,
		&m.Status, &m.Priority, &providerID, &provName, &fromAddr, &m.Attempts, &m.MaxAttempts, &nextAt,
		&errMsg, &scheduledAt, &m.CreatedAt, &sentAt, &m.UpdatedAt,
	)
	if err != nil {
		return mailMessageRecord{}, err
	}
	m.BatchID = toInt64Ptr(batchID)
	m.IdempotencyKey = idem.String
	m.SenderUserID = senderID.String
	m.SenderUserName = senderName.String
	m.TemplateCode = tmplCode.String
	m.RecipientName = rcptName.String
	m.FromName = fromName.String
	m.HTMLBody = htmlBody.String
	m.PlainText = plainText.String
	m.InlineImagesJSON = inlineJSON.String
	m.ProviderID = toInt64Ptr(providerID)
	m.ProviderName = provName.String
	m.FromAddress = fromAddr.String
	m.NextAttemptAt = toTimePtr(nextAt)
	m.ErrorMessage = errMsg.String
	m.ScheduledAt = toTimePtr(scheduledAt)
	m.SentAt = toTimePtr(sentAt)
	return m, nil
}

func (s *mysqlStore) FindMessageByIdempotencyKey(ctx context.Context, key string) (mailMessageRecord, bool, error) {
	if strings.TrimSpace(key) == "" {
		return mailMessageRecord{}, false, nil
	}
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+msgSelectCols+` FROM pmail_message WHERE idempotency_key=?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return mailMessageRecord{}, false, nil
	}
	if err != nil {
		return mailMessageRecord{}, false, err
	}
	return m, true, nil
}

func (s *mysqlStore) InsertMessage(ctx context.Context, m mailMessageRecord) (mailMessageRecord, error) {
	now := time.Now()
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	m.UpdatedAt = now
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_message
		(batch_id, idempotency_key, source_app, sender_user_id, sender_user_name, template_code,
		 recipient_email, recipient_name, from_name, subject, html_body, plain_text, inline_images_json,
		 status, priority, provider_id, provider_name, from_address, attempts, max_attempts, next_attempt_at,
		 error_message, scheduled_at, created_at, sent_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nullableInt64(m.BatchID), nullableStr(m.IdempotencyKey), m.SourceApp, nullableStr(m.SenderUserID),
		nullableStr(m.SenderUserName), nullableStr(m.TemplateCode), m.RecipientEmail, nullableStr(m.RecipientName),
		nullableStr(m.FromName), m.Subject, nullableStr(m.HTMLBody), nullableStr(m.PlainText),
		nullableStr(m.InlineImagesJSON), m.Status, m.Priority, nullableInt64(m.ProviderID),
		nullableStr(m.ProviderName), nullableStr(m.FromAddress), m.Attempts, m.MaxAttempts,
		nullableTime(m.NextAttemptAt), nullableStr(m.ErrorMessage), nullableTime(m.ScheduledAt), m.CreatedAt, nullableTime(m.SentAt), m.UpdatedAt,
	)
	if err != nil {
		if isMySQLDuplicate(err) {
			return mailMessageRecord{}, errDuplicateKey
		}
		return mailMessageRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return mailMessageRecord{}, err
	}
	return s.GetMessage(ctx, id)
}

func (s *mysqlStore) GetMessage(ctx context.Context, id int64) (mailMessageRecord, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+msgSelectCols+` FROM pmail_message WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return mailMessageRecord{}, errNotFound
	}
	return m, err
}

func (s *mysqlStore) ListMessages(ctx context.Context, filter messageFilter) (messagePage, error) {
	page := max(1, filter.Page)
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	var where []string
	var args []any
	if filter.Status != "" {
		where = append(where, "status=?")
		args = append(args, filter.Status)
	}
	if filter.SourceApp != "" {
		where = append(where, "source_app=?")
		args = append(args, filter.SourceApp)
	}
	if filter.SenderUserID != "" {
		where = append(where, "sender_user_id=?")
		args = append(args, filter.SenderUserID)
	}
	if filter.BatchID != nil {
		where = append(where, "batch_id=?")
		args = append(args, *filter.BatchID)
	}
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		like := "%" + kw + "%"
		where = append(where, "(recipient_email LIKE ? OR recipient_name LIKE ? OR subject LIKE ? OR error_message LIKE ? OR provider_name LIKE ?)")
		args = append(args, like, like, like, like, like)
	}
	whereSQL := ""
	if len(where) > 0 {
		whereSQL = " WHERE " + strings.Join(where, " AND ")
	}
	var total int64
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pmail_message"+whereSQL, args...).Scan(&total); err != nil {
		return messagePage{}, err
	}
	offset := (page - 1) * pageSize
	queryArgs := append(append([]any{}, args...), pageSize, offset)
	rows, err := s.db.QueryContext(ctx, `SELECT `+msgSelectCols+` FROM pmail_message`+whereSQL+` ORDER BY id DESC LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return messagePage{}, err
	}
	defer rows.Close()
	items := make([]mailMessageRecord, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return messagePage{}, err
		}
		items = append(items, m)
	}
	return messagePage{Items: items, Total: total, Page: page, PageSize: pageSize}, rows.Err()
}

func (s *mysqlStore) ClaimPendingMessages(ctx context.Context, now time.Time, limit int) ([]mailMessageRecord, error) {
	if limit <= 0 {
		limit = 4
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM pmail_message
		WHERE status=? AND (next_attempt_at IS NULL OR next_attempt_at <= ?)
		ORDER BY priority ASC, id ASC LIMIT ?`, msgStatusPending, now, limit)
	if err != nil {
		return nil, err
	}
	var candidateIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		candidateIDs = append(candidateIDs, id)
	}
	rows.Close()

	claimed := make([]mailMessageRecord, 0, len(candidateIDs))
	for _, id := range candidateIDs {
		res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, attempts=attempts+1, updated_at=? WHERE id=? AND status=?`,
			msgStatusSending, now, id, msgStatusPending)
		if err != nil {
			return claimed, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			m, err := s.GetMessage(ctx, id)
			if err == nil {
				claimed = append(claimed, m)
			}
		}
	}
	return claimed, nil
}

func (s *mysqlStore) MarkMessageSent(ctx context.Context, id int64, res deliveryResult, sentAt time.Time, clearContent bool) error {
	var provID sql.NullInt64
	if res.ProviderID > 0 {
		provID = sql.NullInt64{Int64: res.ProviderID, Valid: true}
	}
	if clearContent {
		_, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET
			status=?, provider_id=?, provider_name=?, from_address=?, error_message=NULL,
			html_body=NULL, plain_text=NULL, inline_images_json=NULL, sent_at=?, updated_at=?
			WHERE id=?`,
			msgStatusSent, provID, nullableStr(res.ProviderName), nullableStr(res.FromAddress), sentAt, sentAt, id)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET
		status=?, provider_id=?, provider_name=?, from_address=?, error_message=NULL,
		inline_images_json=NULL, sent_at=?, updated_at=?
		WHERE id=?`,
		msgStatusSent, provID, nullableStr(res.ProviderName), nullableStr(res.FromAddress), sentAt, sentAt, id)
	return err
}

func (s *mysqlStore) MarkMessageFailedOrRetry(ctx context.Context, id int64, errMsg string, retryAt *time.Time) error {
	status := msgStatusFailed
	if retryAt != nil {
		status = msgStatusPending
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=?, next_attempt_at=?, updated_at=? WHERE id=?`,
		status, clipString(errMsg, 1000), nullableTime(retryAt), time.Now(), id)
	return err
}

func (s *mysqlStore) RequeueMessage(ctx context.Context, id int64) (mailMessageRecord, error) {
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=NULL, attempts=0, next_attempt_at=?, updated_at=?
		WHERE id=? AND status=?`, msgStatusPending, now, now, id, msgStatusFailed)
	if err != nil {
		return mailMessageRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, gerr := s.GetMessage(ctx, id); errors.Is(gerr, errNotFound) {
			return mailMessageRecord{}, errNotFound
		}
		return mailMessageRecord{}, errConflict
	}
	return s.GetMessage(ctx, id)
}

func (s *mysqlStore) RequeueFailedBatchMessages(ctx context.Context, batchID int64) (int, error) {
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=NULL, attempts=0, next_attempt_at=?, updated_at=?
		WHERE batch_id=? AND status=?`, msgStatusPending, now, now, batchID, msgStatusFailed)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		_, _ = s.RefreshBatchProgress(ctx, batchID)
	}
	return int(n), nil
}

func (s *mysqlStore) RecoverInterruptedMessages(ctx context.Context, reason string) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT batch_id FROM pmail_message WHERE status=? AND batch_id IS NOT NULL`, msgStatusSending)
	var batchIDs []int64
	if err == nil {
		for rows.Next() {
			var bid int64
			if err := rows.Scan(&bid); err == nil {
				batchIDs = append(batchIDs, bid)
			}
		}
		rows.Close()
	}
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=?, updated_at=? WHERE status=?`,
		msgStatusFailed, clipString(reason, 1000), time.Now(), msgStatusSending)
	if err != nil {
		return 0, err
	}
	for _, bid := range batchIDs {
		_, _ = s.RefreshBatchProgress(ctx, bid)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *mysqlStore) GetAttachmentSetting(ctx context.Context) (attachmentSettingRecord, bool, error) {
	var rec attachmentSettingRecord
	var uid, uname sql.NullString
	var updatedAt sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT attachment_ttl_minutes, max_attachment_mb, updated_by, updated_by_name, updated_at FROM pmail_setting WHERE id=1`).
		Scan(&rec.TTLMinutes, &rec.MaxFileMB, &uid, &uname, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return attachmentSettingRecord{}, false, nil
	}
	if err != nil {
		return attachmentSettingRecord{}, false, err
	}
	rec.UpdatedBy = uid.String
	rec.UpdatedByName = uname.String
	rec.UpdatedAt = toTimePtr(updatedAt)
	return rec, true, nil
}

func (s *mysqlStore) SaveAttachmentSetting(ctx context.Context, ttlMinutes, maxFileMB int, userID, userName string) (attachmentSettingRecord, error) {
	now := time.Now()
	_, err := s.db.ExecContext(ctx, `INSERT INTO pmail_setting (id, attachment_ttl_minutes, max_attachment_mb, updated_by, updated_by_name, updated_at)
		VALUES (1, ?, ?, ?, ?, ?)
		ON DUPLICATE KEY UPDATE attachment_ttl_minutes=VALUES(attachment_ttl_minutes), max_attachment_mb=VALUES(max_attachment_mb),
		updated_by=VALUES(updated_by), updated_by_name=VALUES(updated_by_name), updated_at=VALUES(updated_at)`,
		ttlMinutes, maxFileMB, nullableStr(userID), nullableStr(userName), now)
	if err != nil {
		return attachmentSettingRecord{}, err
	}
	rec, _, err := s.GetAttachmentSetting(ctx)
	return rec, err
}

const attachmentSelectCols = `id, object_key, file_name, content_type, size_bytes, sha256, uploader_user_id, uploader_user_name, ttl_minutes, expires_at, created_at`

func scanAttachment(scanner interface{ Scan(...any) error }) (attachmentRecord, error) {
	var a attachmentRecord
	err := scanner.Scan(&a.ID, &a.ObjectKey, &a.FileName, &a.ContentType, &a.SizeBytes, &a.SHA256,
		&a.UploaderUserID, &a.UploaderUserName, &a.TTLMinutes, &a.ExpiresAt, &a.CreatedAt)
	return a, err
}

func (s *mysqlStore) CreateAttachment(ctx context.Context, rec attachmentRecord) (attachmentRecord, error) {
	now := time.Now()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_attachment
		(object_key, file_name, content_type, size_bytes, sha256, uploader_user_id, uploader_user_name, ttl_minutes, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ObjectKey, rec.FileName, rec.ContentType, rec.SizeBytes, rec.SHA256,
		rec.UploaderUserID, rec.UploaderUserName, rec.TTLMinutes, rec.ExpiresAt, rec.CreatedAt)
	if err != nil {
		return attachmentRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return attachmentRecord{}, err
	}
	return s.GetAttachment(ctx, id)
}

func (s *mysqlStore) GetAttachment(ctx context.Context, id int64) (attachmentRecord, error) {
	a, err := scanAttachment(s.db.QueryRowContext(ctx, `SELECT `+attachmentSelectCols+` FROM pmail_attachment WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return attachmentRecord{}, errNotFound
	}
	return a, err
}

func (s *mysqlStore) GetAttachmentsByIDs(ctx context.Context, ids []int64) ([]attachmentRecord, error) {
	if len(ids) == 0 {
		return []attachmentRecord{}, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+attachmentSelectCols+` FROM pmail_attachment WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[int64]attachmentRecord, len(ids))
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		byID[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]attachmentRecord, 0, len(ids))
	for _, id := range ids {
		if a, ok := byID[id]; ok {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *mysqlStore) ListAttachments(ctx context.Context, uploaderUserID string, limit int) ([]attachmentRecord, error) {
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	var rows *sql.Rows
	var err error
	if uploaderUserID != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT `+attachmentSelectCols+` FROM pmail_attachment WHERE uploader_user_id=? ORDER BY id DESC LIMIT ?`, uploaderUserID, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `SELECT `+attachmentSelectCols+` FROM pmail_attachment ORDER BY id DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]attachmentRecord, 0)
	for rows.Next() {
		a, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *mysqlStore) UpdateAttachmentExpiry(ctx context.Context, id int64, ttlMinutes int, expiresAt time.Time) (attachmentRecord, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_attachment SET ttl_minutes=?, expires_at=? WHERE id=?`, ttlMinutes, expiresAt, id)
	if err != nil {
		return attachmentRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, gerr := s.GetAttachment(ctx, id); errors.Is(gerr, errNotFound) {
			return attachmentRecord{}, errNotFound
		}
	}
	return s.GetAttachment(ctx, id)
}

func (s *mysqlStore) DeleteAttachment(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pmail_attachment WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

// =========================================================================
// In-memory store implementation for hermetic Go unit & integration tests
// =========================================================================

type memoryStore struct {
	mu                sync.Mutex
	nextProvID        int64
	nextClientID      int64
	nextBatchID       int64
	nextMsgID         int64
	nextAttachmentID  int64
	providers         map[int64]mailProviderRecord
	templates         map[string]storedTemplate
	clients           map[int64]apiClientRecord
	batches           map[int64]composeBatchRecord
	messages          map[int64]mailMessageRecord
	attachments       map[int64]attachmentRecord
	attachmentSetting *attachmentSettingRecord
	nextContactID     int64
	contacts          map[int64]contactRecord
	nextDraftID       int64
	drafts            map[int64]draftRecord
}

func newMemoryStore() *memoryStore {
	return &memoryStore{
		nextProvID:       1,
		nextClientID:     1,
		nextBatchID:      1,
		nextMsgID:        1,
		nextAttachmentID: 1,
		providers:        make(map[int64]mailProviderRecord),
		templates:        make(map[string]storedTemplate),
		clients:          make(map[int64]apiClientRecord),
		batches:          make(map[int64]composeBatchRecord),
		messages:         make(map[int64]mailMessageRecord),
		attachments:      make(map[int64]attachmentRecord),
		contacts:         make(map[int64]contactRecord),
		drafts:           make(map[int64]draftRecord),
	}
}

func (m *memoryStore) Ping(context.Context) error { return nil }
func (m *memoryStore) Close() error               { return nil }

func (m *memoryStore) ListProviders(context.Context) ([]mailProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]mailProviderRecord, 0, len(m.providers))
	for _, p := range m.providers {
		p.CCAddresses = slices.Clone(p.CCAddresses)
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b mailProviderRecord) int {
		if a.SortOrder != b.SortOrder {
			if a.SortOrder < b.SortOrder {
				return -1
			}
			return 1
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out, nil
}

func (m *memoryStore) ListEnabledProviders(ctx context.Context) ([]mailProviderRecord, error) {
	all, _ := m.ListProviders(ctx)
	out := make([]mailProviderRecord, 0, len(all))
	for _, p := range all {
		if p.Enabled {
			out = append(out, p)
		}
	}
	return out, nil
}

func (m *memoryStore) CountEnabledProviders(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, p := range m.providers {
		if p.Enabled {
			n++
		}
	}
	return n, nil
}

func (m *memoryStore) GetProvider(_ context.Context, id int64) (mailProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.providers[id]
	if !ok {
		return mailProviderRecord{}, errNotFound
	}
	p.CCAddresses = slices.Clone(p.CCAddresses)
	return p, nil
}

func (m *memoryStore) CreateProvider(_ context.Context, p mailProviderRecord) (mailProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.providers) >= maxProviders {
		return mailProviderRecord{}, errProviderLimit
	}
	maxOrder := 0
	for _, existing := range m.providers {
		if existing.SortOrder > maxOrder {
			maxOrder = existing.SortOrder
		}
	}
	now := time.Now()
	p.ID = m.nextProvID
	m.nextProvID++
	p.SortOrder = maxOrder + 1
	p.CreatedAt = now
	p.UpdatedAt = now
	p.CCAddresses = slices.Clone(p.CCAddresses)
	m.providers[p.ID] = p
	return p, nil
}

func (m *memoryStore) UpdateProvider(_ context.Context, p mailProviderRecord, updateSecret bool) (mailProviderRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.providers[p.ID]
	if !ok {
		return mailProviderRecord{}, errNotFound
	}
	cur.Name = p.Name
	cur.Driver = p.Driver
	cur.Host = p.Host
	cur.Port = p.Port
	cur.Username = p.Username
	if updateSecret {
		cur.PasswordSecret = p.PasswordSecret
	}
	cur.FromAddress = p.FromAddress
	cur.FromName = p.FromName
	cur.ReplyTo = p.ReplyTo
	cur.CCAddresses = slices.Clone(p.CCAddresses)
	cur.Security = p.Security
	cur.Enabled = p.Enabled
	cur.RateLimitPerMin = p.RateLimitPerMin
	cur.UpdatedAt = time.Now()
	m.providers[p.ID] = cur
	return cur, nil
}

func (m *memoryStore) DeleteProvider(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.providers[id]; !ok {
		return errNotFound
	}
	delete(m.providers, id)
	return nil
}

func (m *memoryStore) ReorderProviders(ctx context.Context, ids []int64) ([]mailProviderRecord, error) {
	m.mu.Lock()
	if len(ids) != len(m.providers) {
		m.mu.Unlock()
		return nil, errConflict
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if _, ok := m.providers[id]; !ok || seen[id] {
			m.mu.Unlock()
			return nil, errConflict
		}
		seen[id] = true
	}
	now := time.Now()
	for i, id := range ids {
		p := m.providers[id]
		p.SortOrder = i + 1
		p.UpdatedAt = now
		m.providers[id] = p
	}
	m.mu.Unlock()
	return m.ListProviders(ctx)
}

func (m *memoryStore) RecordProviderSuccess(_ context.Context, id int64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.providers[id]; ok {
		t := at
		p.LastSuccessAt = &t
		m.providers[id] = p
	}
	return nil
}

func (m *memoryStore) RecordProviderFailure(_ context.Context, id int64, at time.Time, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.providers[id]; ok {
		t := at
		p.LastFailureAt = &t
		p.LastError = errMsg
		m.providers[id] = p
	}
	return nil
}

func (m *memoryStore) GetTemplate(_ context.Context, code string) (storedTemplate, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.templates[code]
	return t, ok, nil
}

func (m *memoryStore) ListTemplates(context.Context) (map[string]storedTemplate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]storedTemplate, len(m.templates))
	for k, v := range m.templates {
		out[k] = v
	}
	return out, nil
}

func (m *memoryStore) SaveTemplate(_ context.Context, code, subject, body string, expectedVersion int, userID, userName string) (storedTemplate, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.templates[code]
	if expectedVersion <= 0 {
		if exists {
			return storedTemplate{}, errConflict
		}
		t := storedTemplate{
			Code:          code,
			Subject:       subject,
			HTML:          body,
			Customized:    true,
			UpdatedBy:     userID,
			UpdatedByName: userName,
			UpdatedAt:     time.Now(),
			Version:       1,
		}
		m.templates[code] = t
		return t, nil
	}
	if !exists || cur.Version != expectedVersion {
		return storedTemplate{}, errConflict
	}
	cur.Subject = subject
	cur.HTML = body
	cur.UpdatedBy = userID
	cur.UpdatedByName = userName
	cur.UpdatedAt = time.Now()
	cur.Version++
	m.templates[code] = cur
	return cur, nil
}

func (m *memoryStore) ResetTemplate(_ context.Context, code string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.templates, code)
	return nil
}

func (m *memoryStore) ListClients(context.Context) ([]apiClientRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]apiClientRecord, 0, len(m.clients))
	for _, c := range m.clients {
		c.AllowedTemplates = slices.Clone(c.AllowedTemplates)
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b apiClientRecord) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	return out, nil
}

func (m *memoryStore) GetClient(_ context.Context, id int64) (apiClientRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[id]
	if !ok {
		return apiClientRecord{}, errNotFound
	}
	c.AllowedTemplates = slices.Clone(c.AllowedTemplates)
	return c, nil
}

func (m *memoryStore) FindClientByTokenHash(_ context.Context, tokenHash string) (apiClientRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range m.clients {
		if c.TokenHash == tokenHash {
			c.AllowedTemplates = slices.Clone(c.AllowedTemplates)
			return c, true, nil
		}
	}
	return apiClientRecord{}, false, nil
}

func (m *memoryStore) CreateClient(_ context.Context, c apiClientRecord) (apiClientRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.clients) >= maxClients {
		return apiClientRecord{}, errClientLimit
	}
	for _, existing := range m.clients {
		if strings.EqualFold(existing.ClientCode, c.ClientCode) || existing.TokenHash == c.TokenHash {
			return apiClientRecord{}, errDuplicateKey
		}
	}
	now := time.Now()
	c.ID = m.nextClientID
	m.nextClientID++
	c.CreatedAt = now
	c.UpdatedAt = now
	c.AllowedTemplates = slices.Clone(c.AllowedTemplates)
	m.clients[c.ID] = c
	return c, nil
}

func (m *memoryStore) UpdateClient(_ context.Context, c apiClientRecord) (apiClientRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.clients[c.ID]
	if !ok {
		return apiClientRecord{}, errNotFound
	}
	cur.Name = c.Name
	cur.Description = c.Description
	cur.AllowedTemplates = slices.Clone(c.AllowedTemplates)
	cur.Enabled = c.Enabled
	cur.UpdatedAt = time.Now()
	m.clients[c.ID] = cur
	return cur, nil
}

func (m *memoryStore) RotateClientToken(_ context.Context, id int64, tokenHash, tokenPrefix string) (apiClientRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.clients[id]
	if !ok {
		return apiClientRecord{}, errNotFound
	}
	cur.TokenHash = tokenHash
	cur.TokenPrefix = tokenPrefix
	cur.UpdatedAt = time.Now()
	m.clients[id] = cur
	return cur, nil
}

func (m *memoryStore) DeleteClient(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.clients[id]; !ok {
		return errNotFound
	}
	delete(m.clients, id)
	return nil
}

func (m *memoryStore) TouchClientLastUsed(_ context.Context, id int64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.clients[id]; ok {
		t := at
		cur.LastUsedAt = &t
		m.clients[id] = cur
	}
	return nil
}

func (m *memoryStore) CreateBatch(_ context.Context, b composeBatchRecord) (composeBatchRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b.ID = m.nextBatchID
	m.nextBatchID++
	b.CreatedAt = time.Now()
	b.Status = batchStatusRunning
	if b.ScheduledAt != nil && b.ScheduledAt.After(b.CreatedAt) {
		b.Status = batchStatusScheduled
	}
	m.batches[b.ID] = b
	return b, nil
}

func (m *memoryStore) GetBatch(_ context.Context, id int64) (composeBatchRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[id]
	if !ok {
		return composeBatchRecord{}, errNotFound
	}
	return b, nil
}

func (m *memoryStore) ListBatches(_ context.Context, senderUserID string, limit int) ([]composeBatchRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	out := make([]composeBatchRecord, 0, len(m.batches))
	for _, b := range m.batches {
		if senderUserID != "" && b.SenderUserID != senderUserID {
			continue
		}
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b composeBatchRecord) int {
		if a.ID > b.ID {
			return -1
		}
		return 1
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memoryStore) RefreshBatchProgress(_ context.Context, batchID int64) (composeBatchRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.batches[batchID]
	if !ok {
		return composeBatchRecord{}, errNotFound
	}
	total, sent, failed, canceled, pending := 0, 0, 0, 0, 0
	for _, msg := range m.messages {
		if msg.BatchID != nil && *msg.BatchID == batchID {
			total++
			switch msg.Status {
			case msgStatusSent:
				sent++
			case msgStatusFailed:
				failed++
			case msgStatusCanceled:
				canceled++
			default:
				pending++
			}
		}
	}
	now := time.Now()
	b.TotalCount = total
	b.SentCount = sent
	b.FailedCount = failed
	b.CanceledCount = canceled
	b.Status = deriveBatchStatus(sent, failed, canceled, pending, b.ScheduledAt, now)
	if pending == 0 {
		b.FinishedAt = &now
	} else {
		b.FinishedAt = nil
	}
	m.batches[batchID] = b
	return b, nil
}

func (m *memoryStore) FindMessageByIdempotencyKey(_ context.Context, key string) (mailMessageRecord, bool, error) {
	if strings.TrimSpace(key) == "" {
		return mailMessageRecord{}, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, msg := range m.messages {
		if msg.IdempotencyKey == key {
			return msg, true, nil
		}
	}
	return mailMessageRecord{}, false, nil
}

func (m *memoryStore) InsertMessage(_ context.Context, msg mailMessageRecord) (mailMessageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if msg.IdempotencyKey != "" {
		for _, existing := range m.messages {
			if existing.IdempotencyKey == msg.IdempotencyKey {
				return mailMessageRecord{}, errDuplicateKey
			}
		}
	}
	now := time.Now()
	msg.ID = m.nextMsgID
	m.nextMsgID++
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = now
	}
	msg.UpdatedAt = now
	m.messages[msg.ID] = msg
	return msg, nil
}

func (m *memoryStore) GetMessage(_ context.Context, id int64) (mailMessageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[id]
	if !ok {
		return mailMessageRecord{}, errNotFound
	}
	return msg, nil
}

func (m *memoryStore) ListMessages(_ context.Context, filter messageFilter) (messagePage, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	page := max(1, filter.Page)
	pageSize := filter.PageSize
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	kw := strings.ToLower(strings.TrimSpace(filter.Keyword))
	matched := make([]mailMessageRecord, 0)
	for _, msg := range m.messages {
		if filter.Status != "" && msg.Status != filter.Status {
			continue
		}
		if filter.SourceApp != "" && msg.SourceApp != filter.SourceApp {
			continue
		}
		if filter.SenderUserID != "" && msg.SenderUserID != filter.SenderUserID {
			continue
		}
		if filter.BatchID != nil && (msg.BatchID == nil || *msg.BatchID != *filter.BatchID) {
			continue
		}
		if kw != "" {
			hay := strings.ToLower(msg.RecipientEmail + " " + msg.RecipientName + " " + msg.Subject + " " + msg.ErrorMessage + " " + msg.ProviderName)
			if !strings.Contains(hay, kw) {
				continue
			}
		}
		matched = append(matched, msg)
	}
	slices.SortFunc(matched, func(a, b mailMessageRecord) int {
		if a.ID > b.ID {
			return -1
		}
		return 1
	})
	total := int64(len(matched))
	start := (page - 1) * pageSize
	if start >= len(matched) {
		return messagePage{Items: []mailMessageRecord{}, Total: total, Page: page, PageSize: pageSize}, nil
	}
	end := min(start+pageSize, len(matched))
	return messagePage{Items: matched[start:end], Total: total, Page: page, PageSize: pageSize}, nil
}

func (m *memoryStore) ClaimPendingMessages(_ context.Context, now time.Time, limit int) ([]mailMessageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 4
	}
	candidates := make([]mailMessageRecord, 0)
	for _, msg := range m.messages {
		if msg.Status == msgStatusPending && (msg.NextAttemptAt == nil || !msg.NextAttemptAt.After(now)) {
			candidates = append(candidates, msg)
		}
	}
	slices.SortFunc(candidates, func(a, b mailMessageRecord) int {
		if a.Priority != b.Priority {
			if a.Priority < b.Priority {
				return -1
			}
			return 1
		}
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	out := make([]mailMessageRecord, 0, len(candidates))
	for _, msg := range candidates {
		msg.Status = msgStatusSending
		msg.Attempts++
		msg.UpdatedAt = now
		m.messages[msg.ID] = msg
		out = append(out, msg)
	}
	return out, nil
}

func (m *memoryStore) MarkMessageSent(_ context.Context, id int64, res deliveryResult, sentAt time.Time, clearContent bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[id]
	if !ok {
		return errNotFound
	}
	msg.Status = msgStatusSent
	if res.ProviderID > 0 {
		pid := res.ProviderID
		msg.ProviderID = &pid
	}
	msg.ProviderName = res.ProviderName
	msg.FromAddress = res.FromAddress
	msg.ErrorMessage = ""
	msg.InlineImagesJSON = ""
	if clearContent {
		msg.HTMLBody = ""
		msg.PlainText = ""
	}
	t := sentAt
	msg.SentAt = &t
	msg.UpdatedAt = sentAt
	m.messages[id] = msg
	return nil
}

func (m *memoryStore) MarkMessageFailedOrRetry(_ context.Context, id int64, errMsg string, retryAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[id]
	if !ok {
		return errNotFound
	}
	if retryAt != nil {
		msg.Status = msgStatusPending
		t := *retryAt
		msg.NextAttemptAt = &t
	} else {
		msg.Status = msgStatusFailed
		msg.NextAttemptAt = nil
	}
	msg.ErrorMessage = clipString(errMsg, 1000)
	msg.UpdatedAt = time.Now()
	m.messages[id] = msg
	return nil
}

func (m *memoryStore) RequeueMessage(_ context.Context, id int64) (mailMessageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[id]
	if !ok {
		return mailMessageRecord{}, errNotFound
	}
	if msg.Status != msgStatusFailed {
		return mailMessageRecord{}, errConflict
	}
	now := time.Now()
	msg.Status = msgStatusPending
	msg.ErrorMessage = ""
	msg.Attempts = 0
	msg.NextAttemptAt = &now
	msg.UpdatedAt = now
	m.messages[id] = msg
	return msg, nil
}

func (m *memoryStore) RequeueFailedBatchMessages(ctx context.Context, batchID int64) (int, error) {
	m.mu.Lock()
	now := time.Now()
	count := 0
	for id, msg := range m.messages {
		if msg.BatchID != nil && *msg.BatchID == batchID && msg.Status == msgStatusFailed {
			msg.Status = msgStatusPending
			msg.ErrorMessage = ""
			msg.Attempts = 0
			msg.NextAttemptAt = &now
			msg.UpdatedAt = now
			m.messages[id] = msg
			count++
		}
	}
	m.mu.Unlock()
	if count > 0 {
		_, _ = m.RefreshBatchProgress(ctx, batchID)
	}
	return count, nil
}

func (m *memoryStore) RecoverInterruptedMessages(ctx context.Context, reason string) (int64, error) {
	m.mu.Lock()
	var count int64
	batches := make(map[int64]bool)
	now := time.Now()
	for id, msg := range m.messages {
		if msg.Status == msgStatusSending {
			msg.Status = msgStatusFailed
			msg.ErrorMessage = clipString(reason, 1000)
			msg.UpdatedAt = now
			m.messages[id] = msg
			count++
			if msg.BatchID != nil {
				batches[*msg.BatchID] = true
			}
		}
	}
	m.mu.Unlock()
	for bid := range batches {
		_, _ = m.RefreshBatchProgress(ctx, bid)
	}
	return count, nil
}

func (m *memoryStore) GetAttachmentSetting(context.Context) (attachmentSettingRecord, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.attachmentSetting == nil {
		return attachmentSettingRecord{}, false, nil
	}
	return *m.attachmentSetting, true, nil
}

func (m *memoryStore) SaveAttachmentSetting(_ context.Context, ttlMinutes, maxFileMB int, userID, userName string) (attachmentSettingRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	rec := attachmentSettingRecord{
		TTLMinutes:    ttlMinutes,
		MaxFileMB:     maxFileMB,
		UpdatedBy:     userID,
		UpdatedByName: userName,
		UpdatedAt:     &now,
	}
	m.attachmentSetting = &rec
	return rec, nil
}

func (m *memoryStore) CreateAttachment(_ context.Context, rec attachmentRecord) (attachmentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec.ID = m.nextAttachmentID
	m.nextAttachmentID++
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now()
	}
	m.attachments[rec.ID] = rec
	return rec, nil
}

func (m *memoryStore) GetAttachment(_ context.Context, id int64) (attachmentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.attachments[id]
	if !ok {
		return attachmentRecord{}, errNotFound
	}
	return rec, nil
}

func (m *memoryStore) GetAttachmentsByIDs(_ context.Context, ids []int64) ([]attachmentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]attachmentRecord, 0, len(ids))
	for _, id := range ids {
		if rec, ok := m.attachments[id]; ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (m *memoryStore) ListAttachments(_ context.Context, uploaderUserID string, limit int) ([]attachmentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 || limit > 100 {
		limit = 40
	}
	out := make([]attachmentRecord, 0, len(m.attachments))
	for _, rec := range m.attachments {
		if uploaderUserID != "" && rec.UploaderUserID != uploaderUserID {
			continue
		}
		out = append(out, rec)
	}
	slices.SortFunc(out, func(a, b attachmentRecord) int {
		if a.ID > b.ID {
			return -1
		}
		return 1
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *memoryStore) UpdateAttachmentExpiry(_ context.Context, id int64, ttlMinutes int, expiresAt time.Time) (attachmentRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.attachments[id]
	if !ok {
		return attachmentRecord{}, errNotFound
	}
	rec.TTLMinutes = ttlMinutes
	rec.ExpiresAt = expiresAt
	m.attachments[id] = rec
	return rec, nil
}

func (m *memoryStore) DeleteAttachment(_ context.Context, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.attachments[id]; !ok {
		return errNotFound
	}
	delete(m.attachments, id)
	return nil
}
