package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// =========================================================================
// Compose drafts: full content lives as a JSON object in private OSS; MySQL
// only keeps a lightweight index (owner, subject, counts, object key).
// =========================================================================

const (
	maxDraftsPerUser       = 100
	maxDraftRecipients     = 5000
	maxDraftBodyBytes      = 2 << 20
	maxDraftRequestBytes   = 4 << 20
	maxDraftObjectBytes    = 6 << 20
	draftContentVersion    = 1
	draftObjectContentType = "application/json; charset=utf-8"
)

var errDraftLimit = errors.New("draft limit reached")

type draftRecord struct {
	ID              int64     `json:"id"`
	OwnerUserID     string    `json:"-"`
	ObjectKey       string    `json:"-"`
	Subject         string    `json:"subject"`
	RecipientCount  int       `json:"recipientCount"`
	AttachmentCount int       `json:"attachmentCount"`
	SizeBytes       int64     `json:"sizeBytes"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}

type draftRecipient struct {
	Email  string `json:"email"`
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
}

// draftContent is the document stored in OSS.
type draftContent struct {
	Version       int              `json:"version"`
	Subject       string           `json:"subject"`
	Body          string           `json:"body"`
	Format        string           `json:"format"`
	WrapLayout    bool             `json:"wrapLayout"`
	Recipients    []draftRecipient `json:"recipients"`
	AttachmentIDs []int64          `json:"attachmentIds"`
	SavedAt       time.Time        `json:"savedAt"`
	SavedBy       string           `json:"savedBy,omitempty"`
}

type draftStore interface {
	ListDrafts(ctx context.Context, ownerUserID string) ([]draftRecord, error)
	GetDraft(ctx context.Context, ownerUserID string, id int64) (draftRecord, error)
	CreateDraft(ctx context.Context, rec draftRecord) (draftRecord, error)
	UpdateDraftMeta(ctx context.Context, rec draftRecord) (draftRecord, error)
	DeleteDraft(ctx context.Context, ownerUserID string, id int64) error
}

const draftTableDDL = `CREATE TABLE IF NOT EXISTS pmail_draft (
		id BIGINT NOT NULL AUTO_INCREMENT,
		owner_user_id VARCHAR(64) NOT NULL,
		object_key VARCHAR(512) NOT NULL,
		subject VARCHAR(255) NOT NULL DEFAULT '',
		recipient_count INT NOT NULL DEFAULT 0,
		attachment_count INT NOT NULL DEFAULT 0,
		size_bytes BIGINT NOT NULL DEFAULT 0,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		UNIQUE KEY uk_pmail_draft_key (object_key),
		KEY idx_pmail_draft_owner (owner_user_id, updated_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`

func init() {
	mysqlSchemaDDL = append(mysqlSchemaDDL, draftTableDDL)
}

// ---------------- MySQL ----------------

const draftSelectCols = `id, owner_user_id, object_key, subject, recipient_count, attachment_count, size_bytes, created_at, updated_at`

func scanDraft(scanner interface{ Scan(...any) error }) (draftRecord, error) {
	var d draftRecord
	err := scanner.Scan(&d.ID, &d.OwnerUserID, &d.ObjectKey, &d.Subject, &d.RecipientCount, &d.AttachmentCount, &d.SizeBytes, &d.CreatedAt, &d.UpdatedAt)
	return d, err
}

func (s *mysqlStore) ListDrafts(ctx context.Context, ownerUserID string) ([]draftRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+draftSelectCols+` FROM pmail_draft WHERE owner_user_id=? ORDER BY updated_at DESC, id DESC LIMIT ?`, ownerUserID, maxDraftsPerUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]draftRecord, 0)
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *mysqlStore) GetDraft(ctx context.Context, ownerUserID string, id int64) (draftRecord, error) {
	d, err := scanDraft(s.db.QueryRowContext(ctx, `SELECT `+draftSelectCols+` FROM pmail_draft WHERE id=? AND owner_user_id=?`, id, ownerUserID))
	if errors.Is(err, sql.ErrNoRows) {
		return draftRecord{}, errNotFound
	}
	return d, err
}

func (s *mysqlStore) CreateDraft(ctx context.Context, rec draftRecord) (draftRecord, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmail_draft WHERE owner_user_id=?`, rec.OwnerUserID).Scan(&n); err != nil {
		return draftRecord{}, err
	}
	if n >= maxDraftsPerUser {
		return draftRecord{}, errDraftLimit
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_draft
		(owner_user_id, object_key, subject, recipient_count, attachment_count, size_bytes, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.OwnerUserID, rec.ObjectKey, rec.Subject, rec.RecipientCount, rec.AttachmentCount, rec.SizeBytes, now, now)
	if err != nil {
		return draftRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return draftRecord{}, err
	}
	return s.GetDraft(ctx, rec.OwnerUserID, id)
}

func (s *mysqlStore) UpdateDraftMeta(ctx context.Context, rec draftRecord) (draftRecord, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_draft SET subject=?, recipient_count=?, attachment_count=?, size_bytes=?, updated_at=?
		WHERE id=? AND owner_user_id=?`,
		rec.Subject, rec.RecipientCount, rec.AttachmentCount, rec.SizeBytes, time.Now(), rec.ID, rec.OwnerUserID)
	if err != nil {
		return draftRecord{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// RowsAffected is 0 when nothing changed as well; confirm existence.
		if _, gerr := s.GetDraft(ctx, rec.OwnerUserID, rec.ID); gerr != nil {
			return draftRecord{}, gerr
		}
	}
	return s.GetDraft(ctx, rec.OwnerUserID, rec.ID)
}

func (s *mysqlStore) DeleteDraft(ctx context.Context, ownerUserID string, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pmail_draft WHERE id=? AND owner_user_id=?`, id, ownerUserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

// ---------------- In-memory (tests) ----------------

func (m *memoryStore) ListDrafts(_ context.Context, ownerUserID string) ([]draftRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]draftRecord, 0)
	for _, d := range m.drafts {
		if d.OwnerUserID == ownerUserID {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b draftRecord) int {
		if c := b.UpdatedAt.Compare(a.UpdatedAt); c != 0 {
			return c
		}
		return int(b.ID - a.ID)
	})
	return out, nil
}

func (m *memoryStore) GetDraft(_ context.Context, ownerUserID string, id int64) (draftRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.drafts[id]
	if !ok || d.OwnerUserID != ownerUserID {
		return draftRecord{}, errNotFound
	}
	return d, nil
}

func (m *memoryStore) CreateDraft(_ context.Context, rec draftRecord) (draftRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.drafts == nil {
		m.drafts = make(map[int64]draftRecord)
	}
	n := 0
	for _, d := range m.drafts {
		if d.OwnerUserID == rec.OwnerUserID {
			n++
		}
	}
	if n >= maxDraftsPerUser {
		return draftRecord{}, errDraftLimit
	}
	m.nextDraftID++
	now := time.Now()
	rec.ID, rec.CreatedAt, rec.UpdatedAt = m.nextDraftID, now, now
	m.drafts[rec.ID] = rec
	return rec, nil
}

func (m *memoryStore) UpdateDraftMeta(_ context.Context, rec draftRecord) (draftRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.drafts[rec.ID]
	if !ok || cur.OwnerUserID != rec.OwnerUserID {
		return draftRecord{}, errNotFound
	}
	cur.Subject, cur.RecipientCount, cur.AttachmentCount, cur.SizeBytes = rec.Subject, rec.RecipientCount, rec.AttachmentCount, rec.SizeBytes
	cur.UpdatedAt = time.Now()
	m.drafts[cur.ID] = cur
	return cur, nil
}

func (m *memoryStore) DeleteDraft(_ context.Context, ownerUserID string, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	d, ok := m.drafts[id]
	if !ok || d.OwnerUserID != ownerUserID {
		return errNotFound
	}
	delete(m.drafts, id)
	return nil
}

// ---------------- HTTP handlers ----------------

func draftObjectKey(prefix, ownerUserID string) string {
	sum := sha256.Sum256([]byte(ownerUserID))
	return fmt.Sprintf("%sdrafts/%s/%s.json", prefix, hex.EncodeToString(sum[:8]), randomToken()[:24])
}

func normalizeDraftContent(in draftContent) (draftContent, error) {
	out := draftContent{
		Version:    draftContentVersion,
		Subject:    clipString(in.Subject, 200),
		Body:       in.Body,
		Format:     "html",
		WrapLayout: in.WrapLayout,
	}
	if strings.ToLower(strings.TrimSpace(in.Format)) == "text" {
		out.Format = "text"
	}
	if len(out.Body) > maxDraftBodyBytes {
		return draftContent{}, fmt.Errorf("草稿正文过大（最大 %d MB），请精简内容或将图片上传为 OSS 附件", maxDraftBodyBytes>>20)
	}
	if len(in.Recipients) > maxDraftRecipients {
		return draftContent{}, fmt.Errorf("草稿最多保存 %d 位收件人", maxDraftRecipients)
	}
	seen := make(map[string]bool, len(in.Recipients))
	out.Recipients = make([]draftRecipient, 0, len(in.Recipients))
	for _, r := range in.Recipients {
		email := strings.TrimSpace(r.Email)
		if email == "" || len(email) > 255 || strings.ContainsAny(email, "\r\n") {
			continue
		}
		key := strings.ToLower(email)
		if seen[key] {
			continue
		}
		seen[key] = true
		out.Recipients = append(out.Recipients, draftRecipient{
			Email:  email,
			Name:   clipString(r.Name, 100),
			Source: clipString(r.Source, 16),
		})
	}
	out.AttachmentIDs = make([]int64, 0, len(in.AttachmentIDs))
	for _, id := range in.AttachmentIDs {
		if id > 0 && !slices.Contains(out.AttachmentIDs, id) {
			out.AttachmentIDs = append(out.AttachmentIDs, id)
		}
	}
	if len(out.AttachmentIDs) > maxAttachmentsPerCompose {
		return draftContent{}, fmt.Errorf("草稿最多附带 %d 个附件", maxAttachmentsPerCompose)
	}
	if out.Subject == "" && strings.TrimSpace(out.Body) == "" && len(out.Recipients) == 0 && len(out.AttachmentIDs) == 0 {
		return draftContent{}, errors.New("草稿内容为空：请至少填写主题、正文、收件人或附件中的一项")
	}
	return out, nil
}

func (s *mailService) requireDraftStorage(w http.ResponseWriter) bool {
	if s.storage.Enabled() {
		return true
	}
	writeError(w, http.StatusConflict, "OSS_NOT_CONFIGURED", "草稿保存在阿里云 OSS 中，服务端尚未配置 OSS（OSS_BUCKET / OSS_REGION），暂无法使用草稿功能")
	return false
}

// readDraftRequest decodes and validates the draft body, returning the JSON to store.
func (s *mailService) readDraftRequest(w http.ResponseWriter, r *http.Request, user sessionUser) (draftContent, []byte, bool) {
	var in draftContent
	if err := readJSONLimited(w, r, &in, maxDraftRequestBytes); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "DRAFT_TOO_LARGE", fmt.Sprintf("草稿内容过大（最大 %d MB）", maxDraftRequestBytes>>20))
		} else {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求格式不正确")
		}
		return draftContent{}, nil, false
	}
	content, err := normalizeDraftContent(in)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return draftContent{}, nil, false
	}
	content.SavedAt = time.Now().UTC()
	content.SavedBy = user.DisplayName
	data, err := json.Marshal(content)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "序列化草稿失败")
		return draftContent{}, nil, false
	}
	return content, data, true
}

func draftMetaFrom(content draftContent, size int) draftRecord {
	return draftRecord{
		Subject:         content.Subject,
		RecipientCount:  len(content.Recipients),
		AttachmentCount: len(content.AttachmentIDs),
		SizeBytes:       int64(size),
	}
}

func (s *mailService) handleListDrafts(w http.ResponseWriter, r *http.Request, user sessionUser) {
	list, err := s.store.ListDrafts(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取草稿列表失败")
		return
	}
	writeOK(w, list)
}

func (s *mailService) handleCreateDraft(w http.ResponseWriter, r *http.Request, user sessionUser) {
	if !s.requireDraftStorage(w) {
		return
	}
	content, data, ok := s.readDraftRequest(w, r, user)
	if !ok {
		return
	}
	meta := draftMetaFrom(content, len(data))
	meta.OwnerUserID = user.ID
	meta.ObjectKey = draftObjectKey(s.storage.Prefix(), user.ID)

	if err := s.storage.PutPrivate(r.Context(), meta.ObjectKey, bytes.NewReader(data), int64(len(data)), draftObjectContentType); err != nil {
		s.logger.Error("上传草稿到 OSS 失败", "key", meta.ObjectKey, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_UPLOAD_FAILED", "保存草稿到 OSS 失败："+err.Error())
		return
	}
	rec, err := s.store.CreateDraft(r.Context(), meta)
	if err != nil {
		// Roll back the orphaned object.
		if derr := s.storage.Delete(context.WithoutCancel(r.Context()), meta.ObjectKey); derr != nil {
			s.logger.Warn("回滚草稿 OSS 对象失败", "key", meta.ObjectKey, "error", derr)
		}
		if errors.Is(err, errDraftLimit) {
			writeError(w, http.StatusConflict, "DRAFT_LIMIT", fmt.Sprintf("草稿箱最多保存 %d 封草稿，请先删除不需要的草稿", maxDraftsPerUser))
			return
		}
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存草稿记录失败")
		return
	}
	writeOK(w, rec)
}

func (s *mailService) lookupOwnDraft(w http.ResponseWriter, r *http.Request, user sessionUser) (draftRecord, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "草稿不存在")
		return draftRecord{}, false
	}
	rec, err := s.store.GetDraft(r.Context(), user.ID, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "草稿不存在")
		return draftRecord{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询草稿失败")
		return draftRecord{}, false
	}
	return rec, true
}

func (s *mailService) handleGetDraft(w http.ResponseWriter, r *http.Request, user sessionUser) {
	if !s.requireDraftStorage(w) {
		return
	}
	rec, ok := s.lookupOwnDraft(w, r, user)
	if !ok {
		return
	}
	data, err := s.storage.GetObject(r.Context(), rec.ObjectKey, maxDraftObjectBytes)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "DRAFT_CONTENT_MISSING", "草稿内容在 OSS 中已不存在，可删除该草稿记录")
		return
	}
	if err != nil {
		s.logger.Error("从 OSS 读取草稿失败", "id", rec.ID, "key", rec.ObjectKey, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_READ_FAILED", "从 OSS 读取草稿失败："+err.Error())
		return
	}
	var content draftContent
	if err := json.Unmarshal(data, &content); err != nil {
		writeError(w, http.StatusBadGateway, "DRAFT_CORRUPTED", "草稿内容已损坏，无法解析")
		return
	}
	if content.Recipients == nil {
		content.Recipients = []draftRecipient{}
	}
	if content.AttachmentIDs == nil {
		content.AttachmentIDs = []int64{}
	}
	writeOK(w, map[string]any{"draft": rec, "content": content})
}

func (s *mailService) handleUpdateDraft(w http.ResponseWriter, r *http.Request, user sessionUser) {
	if !s.requireDraftStorage(w) {
		return
	}
	rec, ok := s.lookupOwnDraft(w, r, user)
	if !ok {
		return
	}
	content, data, ok := s.readDraftRequest(w, r, user)
	if !ok {
		return
	}
	// PutObject overwrites atomically, so a failed upload leaves the previous version intact.
	if err := s.storage.PutPrivate(r.Context(), rec.ObjectKey, bytes.NewReader(data), int64(len(data)), draftObjectContentType); err != nil {
		s.logger.Error("更新 OSS 草稿失败", "id", rec.ID, "key", rec.ObjectKey, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_UPLOAD_FAILED", "保存草稿到 OSS 失败："+err.Error())
		return
	}
	meta := draftMetaFrom(content, len(data))
	meta.ID, meta.OwnerUserID = rec.ID, user.ID
	updated, err := s.store.UpdateDraftMeta(r.Context(), meta)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "草稿不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "更新草稿记录失败")
		return
	}
	writeOK(w, updated)
}

func (s *mailService) handleDeleteDraft(w http.ResponseWriter, r *http.Request, user sessionUser) {
	rec, ok := s.lookupOwnDraft(w, r, user)
	if !ok {
		return
	}
	if s.storage.Enabled() {
		if err := s.storage.Delete(r.Context(), rec.ObjectKey); err != nil && !errors.Is(err, errNotFound) {
			s.logger.Error("删除 OSS 草稿失败", "id", rec.ID, "key", rec.ObjectKey, "error", err)
			writeError(w, http.StatusBadGateway, "OSS_DELETE_FAILED", "删除 OSS 中的草稿失败："+err.Error())
			return
		}
	}
	if err := s.store.DeleteDraft(r.Context(), user.ID, rec.ID); err != nil && !errors.Is(err, errNotFound) {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除草稿记录失败")
		return
	}
	writeOK(w, nil)
}
