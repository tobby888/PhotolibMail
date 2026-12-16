package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// =========================================================================
// Scheduled sending
//
// Scheduling is entirely server-side: a scheduled mail is rendered at
// submission time and stored in pmail_message as PENDING with
// next_attempt_at = scheduled_at. The background worker only claims PENDING
// rows whose next_attempt_at has passed, so delivery does not depend on any
// browser or client staying online, and survives service restarts (a mail
// whose time passed while the service was down goes out right after start).
// =========================================================================

const (
	maxScheduleAhead = 30 * 24 * time.Hour
	// Console users must pick a time at least this far in the future; API
	// callers passing an earlier (or past) time get immediate delivery.
	minScheduleLead = 30 * time.Second
)

var scheduleLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

// Layouts without an explicit offset are interpreted as Beijing time, the
// time zone used throughout the console.
var scheduleLocalLayouts = []string{
	"2006-01-02T15:04:05",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04",
}

func parseScheduleTime(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	for _, layout := range scheduleLocalLayouts {
		if t, err := time.ParseInLocation(layout, raw, scheduleLocation); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("定时发送时间格式无效，请使用 RFC 3339 格式，例如 2026-01-02T09:00:00+08:00")
}

// resolveSchedule validates a requested send time. It returns nil when the
// mail should be sent immediately (no time given, or — when allowImmediate —
// a time that is already due).
func resolveSchedule(raw string, now time.Time, allowImmediate bool) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	t, err := parseScheduleTime(raw)
	if err != nil {
		return nil, err
	}
	// DATETIME columns keep whole seconds; MySQL would round, so truncate.
	t = t.Truncate(time.Second)
	if t.After(now.Add(maxScheduleAhead)) {
		return nil, fmt.Errorf("定时发送时间最多只能设置在 %d 天以内", int(maxScheduleAhead/(24*time.Hour)))
	}
	if t.Before(now.Add(minScheduleLead)) {
		if allowImmediate {
			return nil, nil
		}
		return nil, errors.New("定时发送时间必须晚于当前时间，请重新选择")
	}
	return &t, nil
}

func formatScheduleTime(t time.Time) string {
	return t.In(scheduleLocation).Format("2006-01-02 15:04")
}

// ---------------- MySQL ----------------

func (s *mysqlStore) CancelPendingMessage(ctx context.Context, id int64, reason string) (mailMessageRecord, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=?, next_attempt_at=NULL,
		inline_images_json=NULL, updated_at=? WHERE id=? AND status=?`,
		msgStatusCanceled, clipString(reason, 1000), time.Now(), id, msgStatusPending)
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

func (s *mysqlStore) CancelPendingBatchMessages(ctx context.Context, batchID int64, reason string) (int, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pmail_message SET status=?, error_message=?, next_attempt_at=NULL,
		inline_images_json=NULL, updated_at=? WHERE batch_id=? AND status=?`,
		msgStatusCanceled, clipString(reason, 1000), time.Now(), batchID, msgStatusPending)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := s.RefreshBatchProgress(ctx, batchID); err != nil {
		return int(n), err
	}
	return int(n), nil
}

// ---------------- In-memory (tests) ----------------

func (m *memoryStore) CancelPendingMessage(_ context.Context, id int64, reason string) (mailMessageRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	msg, ok := m.messages[id]
	if !ok {
		return mailMessageRecord{}, errNotFound
	}
	if msg.Status != msgStatusPending {
		return mailMessageRecord{}, errConflict
	}
	msg.Status = msgStatusCanceled
	msg.ErrorMessage = clipString(reason, 1000)
	msg.NextAttemptAt = nil
	msg.InlineImagesJSON = ""
	msg.UpdatedAt = time.Now()
	m.messages[id] = msg
	return msg, nil
}

func (m *memoryStore) CancelPendingBatchMessages(ctx context.Context, batchID int64, reason string) (int, error) {
	m.mu.Lock()
	now := time.Now()
	count := 0
	for id, msg := range m.messages {
		if msg.BatchID != nil && *msg.BatchID == batchID && msg.Status == msgStatusPending {
			msg.Status = msgStatusCanceled
			msg.ErrorMessage = clipString(reason, 1000)
			msg.NextAttemptAt = nil
			msg.InlineImagesJSON = ""
			msg.UpdatedAt = now
			m.messages[id] = msg
			count++
		}
	}
	m.mu.Unlock()
	if _, err := m.RefreshBatchProgress(ctx, batchID); err != nil {
		return count, err
	}
	return count, nil
}

// ---------------- Console handlers ----------------

func (s *mailService) handleCancelBatch(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信批次不存在")
		return
	}
	batch, err := s.store.GetBatch(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信批次不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取发信批次失败")
		return
	}
	if !user.hasPermission(permAdmin) && batch.SenderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权操作他人的发信批次")
		return
	}
	count, err := s.store.CancelPendingBatchMessages(r.Context(), id, "已由 "+user.DisplayName+" 取消发送")
	if err != nil {
		s.logger.Error("取消发信批次失败", "batchId", id, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "取消发送失败")
		return
	}
	if count == 0 {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "该批次已没有排队待发的邮件，无法取消")
		return
	}
	updated, _ := s.store.GetBatch(r.Context(), id)
	writeOK(w, map[string]any{
		"canceled": count,
		"batch":    updated,
	})
}

func (s *mailService) handleCancelMessage(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信记录不存在")
		return
	}
	msg, err := s.store.GetMessage(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取发信记录失败")
		return
	}
	if !user.hasPermission(permAdmin) && msg.SenderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权取消此邮件")
		return
	}
	updated, ok := s.cancelMessage(r.Context(), w, id, "已由 "+user.DisplayName+" 取消发送")
	if !ok {
		return
	}
	writeOK(w, updated)
}

// ---------------- Machine-to-machine handlers ----------------

// appOwnsMessage hides other applications' mails behind a 404.
func appOwnsMessage(client authenticatedClient, msg mailMessageRecord) bool {
	return client.Code == "bootstrap" || msg.SourceApp == client.Code
}

func (s *mailService) loadAppMessage(w http.ResponseWriter, r *http.Request, client authenticatedClient) (mailMessageRecord, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信记录不存在")
		return mailMessageRecord{}, false
	}
	msg, err := s.store.GetMessage(r.Context(), id)
	if errors.Is(err, errNotFound) || (err == nil && !appOwnsMessage(client, msg)) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信记录不存在")
		return mailMessageRecord{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取发信记录失败")
		return mailMessageRecord{}, false
	}
	return msg, true
}

func appMessageView(msg mailMessageRecord) map[string]any {
	return map[string]any{
		"id":           strconv.FormatInt(msg.ID, 10),
		"status":       msg.Status,
		"scheduledAt":  msg.ScheduledAt,
		"sentAt":       msg.SentAt,
		"errorMessage": msg.ErrorMessage,
		"fromAddress":  msg.FromAddress,
		"providerName": msg.ProviderName,
	}
}

func (s *mailService) handleAppGetMessage(w http.ResponseWriter, r *http.Request, client authenticatedClient) {
	msg, ok := s.loadAppMessage(w, r, client)
	if !ok {
		return
	}
	writeOK(w, appMessageView(msg))
}

func (s *mailService) handleAppCancelMessage(w http.ResponseWriter, r *http.Request, client authenticatedClient) {
	msg, ok := s.loadAppMessage(w, r, client)
	if !ok {
		return
	}
	updated, ok := s.cancelMessage(r.Context(), w, msg.ID, "已由接入应用 "+client.Code+" 取消发送")
	if !ok {
		return
	}
	writeOK(w, appMessageView(updated))
}

func (s *mailService) cancelMessage(ctx context.Context, w http.ResponseWriter, id int64, reason string) (mailMessageRecord, bool) {
	updated, err := s.store.CancelPendingMessage(ctx, id, reason)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信记录不存在")
		return mailMessageRecord{}, false
	}
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "仅排队中（尚未开始投递）的邮件可以取消")
		return mailMessageRecord{}, false
	}
	if err != nil {
		s.logger.Error("取消邮件失败", "messageId", id, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "取消发送失败")
		return mailMessageRecord{}, false
	}
	if updated.BatchID != nil {
		if _, err := s.store.RefreshBatchProgress(ctx, *updated.BatchID); err != nil {
			s.logger.Warn("刷新群发批次进度失败", "batchId", *updated.BatchID, "error", err)
		}
	}
	return updated, true
}
