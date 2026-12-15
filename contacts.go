package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// =========================================================================
// Personal address book (per PhotolibIdp user) and spreadsheet recipient import
// =========================================================================

const (
	maxContactsPerUser   = 2000
	maxContactsPerImport = 1000
)

var errContactLimit = errors.New("contact limit reached")

type contactRecord struct {
	ID          int64     `json:"id"`
	OwnerUserID string    `json:"-"`
	Name        string    `json:"name"`
	Email       string    `json:"email"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

type contactStore interface {
	ListContacts(ctx context.Context, ownerUserID string) ([]contactRecord, error)
	CreateContact(ctx context.Context, rec contactRecord) (contactRecord, error)
	UpdateContact(ctx context.Context, ownerUserID string, id int64, name, email string) (contactRecord, error)
	DeleteContact(ctx context.Context, ownerUserID string, id int64) error
	// UpsertContacts inserts new emails and refreshes names of existing ones (when a name is given).
	UpsertContacts(ctx context.Context, ownerUserID string, items []contactRecord) (created, updated int, err error)
}

const contactTableDDL = `CREATE TABLE IF NOT EXISTS pmail_contact (
		id BIGINT NOT NULL AUTO_INCREMENT,
		owner_user_id VARCHAR(64) NOT NULL,
		name VARCHAR(100) NOT NULL DEFAULT '',
		email VARCHAR(255) NOT NULL,
		created_at DATETIME NOT NULL,
		updated_at DATETIME NOT NULL,
		PRIMARY KEY (id),
		UNIQUE KEY uk_pmail_contact_owner_email (owner_user_id, email)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci`

func init() {
	mysqlSchemaDDL = append(mysqlSchemaDDL, contactTableDDL)
}

// ---------------- MySQL ----------------

func (s *mysqlStore) ListContacts(ctx context.Context, ownerUserID string) ([]contactRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, owner_user_id, name, email, created_at, updated_at
		FROM pmail_contact WHERE owner_user_id=? ORDER BY name, email LIMIT ?`, ownerUserID, maxContactsPerUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]contactRecord, 0)
	for rows.Next() {
		var c contactRecord
		if err := rows.Scan(&c.ID, &c.OwnerUserID, &c.Name, &c.Email, &c.CreatedAt, &c.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *mysqlStore) getContact(ctx context.Context, ownerUserID string, id int64) (contactRecord, error) {
	var c contactRecord
	err := s.db.QueryRowContext(ctx, `SELECT id, owner_user_id, name, email, created_at, updated_at
		FROM pmail_contact WHERE id=? AND owner_user_id=?`, id, ownerUserID).
		Scan(&c.ID, &c.OwnerUserID, &c.Name, &c.Email, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return contactRecord{}, errNotFound
	}
	return c, err
}

func (s *mysqlStore) countContacts(ctx context.Context, ownerUserID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pmail_contact WHERE owner_user_id=?`, ownerUserID).Scan(&n)
	return n, err
}

func (s *mysqlStore) CreateContact(ctx context.Context, rec contactRecord) (contactRecord, error) {
	n, err := s.countContacts(ctx, rec.OwnerUserID)
	if err != nil {
		return contactRecord{}, err
	}
	if n >= maxContactsPerUser {
		return contactRecord{}, errContactLimit
	}
	now := time.Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO pmail_contact (owner_user_id, name, email, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)`, rec.OwnerUserID, rec.Name, rec.Email, now, now)
	if err != nil {
		if isMySQLDuplicate(err) {
			return contactRecord{}, errDuplicateKey
		}
		return contactRecord{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return contactRecord{}, err
	}
	return s.getContact(ctx, rec.OwnerUserID, id)
}

func (s *mysqlStore) UpdateContact(ctx context.Context, ownerUserID string, id int64, name, email string) (contactRecord, error) {
	if _, err := s.getContact(ctx, ownerUserID, id); err != nil {
		return contactRecord{}, err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE pmail_contact SET name=?, email=?, updated_at=? WHERE id=? AND owner_user_id=?`,
		name, email, time.Now(), id, ownerUserID)
	if err != nil {
		if isMySQLDuplicate(err) {
			return contactRecord{}, errDuplicateKey
		}
		return contactRecord{}, err
	}
	return s.getContact(ctx, ownerUserID, id)
}

func (s *mysqlStore) DeleteContact(ctx context.Context, ownerUserID string, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pmail_contact WHERE id=? AND owner_user_id=?`, id, ownerUserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	return nil
}

func (s *mysqlStore) UpsertContacts(ctx context.Context, ownerUserID string, items []contactRecord) (int, int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	existing := make(map[string]contactRecord)
	rows, err := tx.QueryContext(ctx, `SELECT id, name, email FROM pmail_contact WHERE owner_user_id=? FOR UPDATE`, ownerUserID)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var c contactRecord
		if err := rows.Scan(&c.ID, &c.Name, &c.Email); err != nil {
			rows.Close()
			return 0, 0, err
		}
		existing[strings.ToLower(c.Email)] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}

	now := time.Now()
	created, updated := 0, 0
	for _, it := range items {
		key := strings.ToLower(it.Email)
		if cur, ok := existing[key]; ok {
			if it.Name != "" && it.Name != cur.Name {
				if _, err := tx.ExecContext(ctx, `UPDATE pmail_contact SET name=?, updated_at=? WHERE id=?`, it.Name, now, cur.ID); err != nil {
					return 0, 0, err
				}
				cur.Name = it.Name
				existing[key] = cur
				updated++
			}
			continue
		}
		if len(existing) >= maxContactsPerUser {
			return 0, 0, errContactLimit
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO pmail_contact (owner_user_id, name, email, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?)`, ownerUserID, it.Name, it.Email, now, now)
		if err != nil {
			return 0, 0, err
		}
		id, _ := res.LastInsertId()
		existing[key] = contactRecord{ID: id, Name: it.Name, Email: it.Email}
		created++
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return created, updated, nil
}

// ---------------- In-memory (tests) ----------------

func (m *memoryStore) ListContacts(_ context.Context, ownerUserID string) ([]contactRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]contactRecord, 0)
	for _, c := range m.contacts {
		if c.OwnerUserID == ownerUserID {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b contactRecord) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(strings.ToLower(a.Email), strings.ToLower(b.Email))
	})
	return out, nil
}

func (m *memoryStore) contactByEmailLocked(ownerUserID, email string) (contactRecord, bool) {
	for _, c := range m.contacts {
		if c.OwnerUserID == ownerUserID && strings.EqualFold(c.Email, email) {
			return c, true
		}
	}
	return contactRecord{}, false
}

func (m *memoryStore) countContactsLocked(ownerUserID string) int {
	n := 0
	for _, c := range m.contacts {
		if c.OwnerUserID == ownerUserID {
			n++
		}
	}
	return n
}

func (m *memoryStore) insertContactLocked(ownerUserID, name, email string) contactRecord {
	if m.contacts == nil {
		m.contacts = make(map[int64]contactRecord)
	}
	m.nextContactID++
	now := time.Now()
	c := contactRecord{ID: m.nextContactID, OwnerUserID: ownerUserID, Name: name, Email: email, CreatedAt: now, UpdatedAt: now}
	m.contacts[c.ID] = c
	return c
}

func (m *memoryStore) CreateContact(_ context.Context, rec contactRecord) (contactRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.contactByEmailLocked(rec.OwnerUserID, rec.Email); ok {
		return contactRecord{}, errDuplicateKey
	}
	if m.countContactsLocked(rec.OwnerUserID) >= maxContactsPerUser {
		return contactRecord{}, errContactLimit
	}
	return m.insertContactLocked(rec.OwnerUserID, rec.Name, rec.Email), nil
}

func (m *memoryStore) UpdateContact(_ context.Context, ownerUserID string, id int64, name, email string) (contactRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.contacts[id]
	if !ok || c.OwnerUserID != ownerUserID {
		return contactRecord{}, errNotFound
	}
	if other, dup := m.contactByEmailLocked(ownerUserID, email); dup && other.ID != id {
		return contactRecord{}, errDuplicateKey
	}
	c.Name, c.Email, c.UpdatedAt = name, email, time.Now()
	m.contacts[id] = c
	return c, nil
}

func (m *memoryStore) DeleteContact(_ context.Context, ownerUserID string, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.contacts[id]
	if !ok || c.OwnerUserID != ownerUserID {
		return errNotFound
	}
	delete(m.contacts, id)
	return nil
}

func (m *memoryStore) UpsertContacts(_ context.Context, ownerUserID string, items []contactRecord) (int, int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	newCount := 0
	for _, it := range items {
		if _, ok := m.contactByEmailLocked(ownerUserID, it.Email); !ok {
			newCount++
		}
	}
	if m.countContactsLocked(ownerUserID)+newCount > maxContactsPerUser {
		return 0, 0, errContactLimit
	}
	created, updated := 0, 0
	for _, it := range items {
		if cur, ok := m.contactByEmailLocked(ownerUserID, it.Email); ok {
			if it.Name != "" && it.Name != cur.Name {
				cur.Name, cur.UpdatedAt = it.Name, time.Now()
				m.contacts[cur.ID] = cur
				updated++
			}
			continue
		}
		m.insertContactLocked(ownerUserID, it.Name, it.Email)
		created++
	}
	return created, updated, nil
}

// ---------------- HTTP handlers ----------------

type contactInput struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

func normalizeContactInput(in contactInput) (contactInput, error) {
	email := strings.TrimSpace(in.Email)
	if !isValidMailbox(email) {
		return contactInput{}, errors.New("邮箱格式不正确：" + clipString(email, 100))
	}
	return contactInput{Name: clipString(strings.TrimSpace(in.Name), 100), Email: email}, nil
}

func (s *mailService) handleListContacts(w http.ResponseWriter, r *http.Request, user sessionUser) {
	list, err := s.store.ListContacts(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取通讯录失败")
		return
	}
	writeOK(w, list)
}

func (s *mailService) handleCreateContact(w http.ResponseWriter, r *http.Request, user sessionUser) {
	var in contactInput
	if err := readJSONLimited(w, r, &in, 16<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求格式不正确")
		return
	}
	in, err := normalizeContactInput(in)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec, err := s.store.CreateContact(r.Context(), contactRecord{OwnerUserID: user.ID, Name: in.Name, Email: in.Email})
	s.writeContactResult(w, rec, err)
}

func (s *mailService) handleUpdateContact(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "联系人不存在")
		return
	}
	var in contactInput
	if err := readJSONLimited(w, r, &in, 16<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求格式不正确")
		return
	}
	in, err = normalizeContactInput(in)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec, err := s.store.UpdateContact(r.Context(), user.ID, id, in.Name, in.Email)
	s.writeContactResult(w, rec, err)
}

func (s *mailService) writeContactResult(w http.ResponseWriter, rec contactRecord, err error) {
	switch {
	case err == nil:
		writeOK(w, rec)
	case errors.Is(err, errNotFound):
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "联系人不存在")
	case errors.Is(err, errDuplicateKey):
		writeError(w, http.StatusConflict, "DUPLICATE_CONTACT", "通讯录中已存在该邮箱")
	case errors.Is(err, errContactLimit):
		writeError(w, http.StatusConflict, "CONTACT_LIMIT", "通讯录最多保存 "+strconv.Itoa(maxContactsPerUser)+" 位联系人")
	default:
		s.logger.Error("保存联系人失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存联系人失败")
	}
}

func (s *mailService) handleDeleteContact(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "联系人不存在")
		return
	}
	err = s.store.DeleteContact(r.Context(), user.ID, id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "联系人不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除联系人失败")
		return
	}
	writeOK(w, nil)
}

func (s *mailService) handleBatchUpsertContacts(w http.ResponseWriter, r *http.Request, user sessionUser) {
	var req struct {
		Contacts []contactInput `json:"contacts"`
	}
	if err := readJSONLimited(w, r, &req, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求格式不正确")
		return
	}
	if len(req.Contacts) == 0 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请至少提供一位联系人")
		return
	}
	if len(req.Contacts) > maxContactsPerImport {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "单次最多保存 "+strconv.Itoa(maxContactsPerImport)+" 位联系人")
		return
	}
	items := make([]contactRecord, 0, len(req.Contacts))
	seen := make(map[string]int)
	for _, c := range req.Contacts {
		in, err := normalizeContactInput(c)
		if err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		key := strings.ToLower(in.Email)
		if idx, ok := seen[key]; ok {
			if in.Name != "" {
				items[idx].Name = in.Name
			}
			continue
		}
		seen[key] = len(items)
		items = append(items, contactRecord{OwnerUserID: user.ID, Name: in.Name, Email: in.Email})
	}
	created, updated, err := s.store.UpsertContacts(r.Context(), user.ID, items)
	if errors.Is(err, errContactLimit) {
		writeError(w, http.StatusConflict, "CONTACT_LIMIT", "通讯录最多保存 "+strconv.Itoa(maxContactsPerUser)+" 位联系人")
		return
	}
	if err != nil {
		s.logger.Error("批量保存联系人失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "批量保存联系人失败")
		return
	}
	writeOK(w, map[string]int{"created": created, "updated": updated, "skipped": len(items) - created - updated})
}

// handleImportRecipients parses an uploaded .xlsx/.csv and returns the detected recipients.
// Nothing is persisted; the client decides whether to add them to the mail or the address book.
func (s *mailService) handleImportRecipients(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	r.Body = http.MaxBytesReader(w, r.Body, maxImportFileBytes+(1<<20))
	if err := r.ParseMultipartForm(maxImportFileBytes + (1 << 20)); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "表格文件不能超过 5 MB")
			return
		}
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请使用 multipart/form-data 上传表格文件（字段名 file）")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()
	file, header, err := r.FormFile("file")
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请选择要导入的 Excel 文件（字段名 file）")
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxImportFileBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "读取上传文件失败")
		return
	}
	if len(data) > maxImportFileBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", "表格文件不能超过 5 MB")
		return
	}
	res, err := parseRecipientSpreadsheet(header.Filename, data)
	if err != nil {
		writeError(w, http.StatusBadRequest, "IMPORT_FAILED", err.Error())
		return
	}
	writeOK(w, res)
}
