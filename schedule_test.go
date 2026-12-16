package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestResolveSchedule(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, scheduleLocation)

	if got, err := resolveSchedule("  ", now, false); err != nil || got != nil {
		t.Fatalf("empty schedule must mean immediate: %v %v", got, err)
	}
	got, err := resolveSchedule("2026-12-16T12:30:45.9+08:00", now, false)
	if err != nil || got == nil || !got.Equal(time.Date(2026, 12, 16, 12, 30, 45, 0, scheduleLocation)) {
		t.Fatalf("RFC3339 time not parsed/truncated: %v %v", got, err)
	}
	// No offset => Beijing time
	got, err = resolveSchedule("2026-12-17 09:00", now, false)
	if err != nil || got == nil || !got.Equal(time.Date(2026, 12, 17, 9, 0, 0, 0, scheduleLocation)) {
		t.Fatalf("local layout must be read as Beijing time: %v %v", got, err)
	}
	got, err = resolveSchedule("2026-12-17T01:00:00Z", now, false)
	if err != nil || got == nil || formatScheduleTime(*got) != "2026-12-17 09:00" {
		t.Fatalf("UTC time not converted: %v %v", got, err)
	}
	if _, err := resolveSchedule("next friday", now, false); err == nil {
		t.Fatal("garbage must be rejected")
	}
	if _, err := resolveSchedule(now.Add(31*24*time.Hour).Format(time.RFC3339), now, true); err == nil {
		t.Fatal("more than 30 days ahead must be rejected")
	}
	past := now.Add(-time.Hour).Format(time.RFC3339)
	if _, err := resolveSchedule(past, now, false); err == nil {
		t.Fatal("console must reject a past schedule time")
	}
	if got, err := resolveSchedule(past, now, true); err != nil || got != nil {
		t.Fatalf("API must treat a past schedule time as immediate: %v %v", got, err)
	}
}

func makeBatchDue(store *memoryStore, batchID int64) {
	store.mu.Lock()
	defer store.mu.Unlock()
	past := time.Now().Add(-time.Second)
	for id, m := range store.messages {
		if m.BatchID != nil && *m.BatchID == batchID && m.Status == msgStatusPending {
			m.NextAttemptAt = &past
			store.messages[id] = m
		}
	}
	b := store.batches[batchID]
	b.ScheduledAt = &past
	store.batches[batchID] = b
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestScheduledComposeIsHeldByServerAndCanBeCanceled(t *testing.T) {
	var mu sync.Mutex
	var sentTo []string
	svc, handler, store := newTestMailEnv(t, func(_ context.Context, _ smtpServer, _ config, m outgoingMail) error {
		mu.Lock()
		sentTo = append(sentTo, m.To)
		mu.Unlock()
		return nil
	})
	sentCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(sentTo)
	}
	svc.worker.start(context.Background())
	defer svc.worker.stop()

	admin := injectSession(svc, sessionUser{ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true, Permissions: []string{permCompose, permAdmin}})
	minister := injectSession(svc, sessionUser{ID: "2", Username: "minister", DisplayName: "李部长", Permissions: []string{permCompose}})
	other := injectSession(svc, sessionUser{ID: "3", Username: "other", DisplayName: "张部长", Permissions: []string{permCompose}})

	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "notice@example.test", "password": "pwd", "security": "SSL",
	}, admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add provider failed: %d", rec.Code)
	}

	compose := func(scheduledAt string) (int, map[string]any) {
		rec, body := doJSON(t, handler, http.MethodPost, "/api/v1/compose/send", map[string]any{
			"subject":     "周五例会提醒",
			"body":        "请准时参会",
			"format":      "text",
			"recipients":  []map[string]string{{"email": "a@example.test", "name": "甲"}, {"email": "b@example.test", "name": "乙"}},
			"scheduledAt": scheduledAt,
		}, minister, nil)
		return rec.Code, body
	}

	// A past time is rejected for console users
	if code, body := compose(time.Now().Add(-time.Minute).Format(time.RFC3339)); code != http.StatusBadRequest {
		t.Fatalf("past schedule must be rejected, got %d %v", code, body)
	}

	// Schedule one hour ahead: batch is SCHEDULED and the worker leaves it alone
	when := time.Now().Add(time.Hour).Truncate(time.Second)
	code, body := compose(when.Format(time.RFC3339))
	if code != http.StatusOK {
		t.Fatalf("scheduled compose failed: %d %v", code, body)
	}
	batch := body["data"].(map[string]any)
	batchID := int64(batch["id"].(float64))
	if batch["status"] != batchStatusScheduled || batch["scheduledAt"] == nil {
		t.Fatalf("expected SCHEDULED batch with scheduledAt, got %v", batch)
	}
	store.mu.Lock()
	for _, m := range store.messages {
		if m.Status != msgStatusPending || m.ScheduledAt == nil || !m.ScheduledAt.Equal(when) || !m.NextAttemptAt.Equal(when) {
			store.mu.Unlock()
			t.Fatalf("scheduled message not parked until %v: %+v", when, m)
		}
		// {{sentAt}} in the template reflects the planned send time, not submission time
		if !strings.Contains(m.HTMLBody, formatScheduleTime(when)) {
			store.mu.Unlock()
			t.Fatalf("rendered mail should show scheduled send time %s", formatScheduleTime(when))
		}
	}
	store.mu.Unlock()
	svc.worker.wake()
	time.Sleep(300 * time.Millisecond)
	if n := sentCount(); n != 0 {
		t.Fatalf("nothing may be sent before the scheduled time, got %d", n)
	}

	// Once the time arrives the server-side worker delivers without any client involvement
	makeBatchDue(store, batchID)
	svc.worker.wake()
	waitFor(t, "scheduled batch delivery", func() bool {
		b, _ := store.GetBatch(context.Background(), batchID)
		return b.Status == batchStatusCompleted && b.SentCount == 2
	})
	if n := sentCount(); n != 2 {
		t.Fatalf("expected 2 deliveries, got %d", n)
	}

	// Cancelling a delivered batch is a conflict
	rec, _ = doJSON(t, handler, http.MethodPost, fmt.Sprintf("/api/v1/compose/batches/%d/cancel", batchID), nil, minister, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("cancel of completed batch should be 409, got %d", rec.Code)
	}

	// A second scheduled batch can be canceled by its owner (not by another minister)
	code, body = compose(time.Now().Add(2 * time.Hour).Format(time.RFC3339))
	if code != http.StatusOK {
		t.Fatalf("second scheduled compose failed: %d %v", code, body)
	}
	batchID2 := int64(body["data"].(map[string]any)["id"].(float64))
	cancelPath := fmt.Sprintf("/api/v1/compose/batches/%d/cancel", batchID2)
	if rec, _ := doJSON(t, handler, http.MethodPost, cancelPath, nil, other, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("other minister must not cancel, got %d", rec.Code)
	}
	rec, body = doJSON(t, handler, http.MethodPost, cancelPath, nil, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel failed: %d %s", rec.Code, rec.Body.String())
	}
	data := body["data"].(map[string]any)
	b2 := data["batch"].(map[string]any)
	if int(data["canceled"].(float64)) != 2 || b2["status"] != batchStatusCanceled || int(b2["canceledCount"].(float64)) != 2 {
		t.Fatalf("unexpected cancel result: %v", data)
	}
	// Canceled messages never go out, even after their time passes
	makeBatchDue(store, batchID2)
	svc.worker.wake()
	time.Sleep(300 * time.Millisecond)
	if n := sentCount(); n != 2 {
		t.Fatalf("canceled mail must not be delivered, total sent %d", n)
	}

	// Single-message cancel from the delivery log; the batch becomes partially canceled
	code, body = compose(time.Now().Add(3 * time.Hour).Format(time.RFC3339))
	if code != http.StatusOK {
		t.Fatalf("third scheduled compose failed: %d %v", code, body)
	}
	batchID3 := int64(body["data"].(map[string]any)["id"].(float64))
	bid3 := batchID3
	page, _ := store.ListMessages(context.Background(), messageFilter{BatchID: &bid3})
	msgID := page.Items[0].ID
	if rec, _ := doJSON(t, handler, http.MethodPost, fmt.Sprintf("/api/v1/messages/%d/cancel", msgID), nil, other, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("other minister must not cancel message, got %d", rec.Code)
	}
	rec, body = doJSON(t, handler, http.MethodPost, fmt.Sprintf("/api/v1/messages/%d/cancel", msgID), nil, minister, nil)
	if rec.Code != http.StatusOK || body["data"].(map[string]any)["status"] != msgStatusCanceled {
		t.Fatalf("message cancel failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := doJSON(t, handler, http.MethodPost, fmt.Sprintf("/api/v1/messages/%d/cancel", msgID), nil, minister, nil); rec.Code != http.StatusConflict {
		t.Fatalf("second cancel should be 409, got %d", rec.Code)
	}
	b3, _ := store.GetBatch(context.Background(), batchID3)
	if b3.Status != batchStatusScheduled || b3.CanceledCount != 1 {
		t.Fatalf("batch should stay scheduled with one canceled message: %+v", b3)
	}
	makeBatchDue(store, batchID3)
	svc.worker.wake()
	waitFor(t, "partially canceled batch delivery", func() bool {
		b, _ := store.GetBatch(context.Background(), batchID3)
		return b.Status == batchStatusCompleted && b.SentCount == 1 && b.CanceledCount == 1
	})
	if n := sentCount(); n != 3 {
		t.Fatalf("expected exactly one more delivery, total sent %d", n)
	}
}

func TestScheduledSendViaAppAPI(t *testing.T) {
	var mu sync.Mutex
	sent := 0
	svc, handler, store := newTestMailEnv(t, func(_ context.Context, _ smtpServer, _ config, _ outgoingMail) error {
		mu.Lock()
		sent++
		mu.Unlock()
		return nil
	})
	svc.worker.start(context.Background())
	defer svc.worker.stop()
	admin := injectSession(svc, sessionUser{ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true, Permissions: []string{permAdmin}})
	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "notice@example.test", "password": "pwd", "security": "SSL",
	}, admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add provider failed: %d", rec.Code)
	}
	newClient := func(code string) map[string]string {
		rec, body := doJSON(t, handler, http.MethodPost, "/api/v1/clients", map[string]any{"name": code, "clientCode": code}, admin, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("create client failed: %d %s", rec.Code, rec.Body.String())
		}
		return map[string]string{"Authorization": "Bearer " + body["data"].(map[string]any)["token"].(string)}
	}
	photolib := newClient("photolib")
	deplyt := newClient("deplyt")

	send := func(extra map[string]any) (int, map[string]any) {
		req := map[string]any{"to": "user@example.test", "subject": "清算提醒", "plainText": "请于今日完成清算"}
		for k, v := range extra {
			req[k] = v
		}
		rec, body := doJSON(t, handler, http.MethodPost, "/api/v1/send", req, nil, photolib)
		return rec.Code, body
	}

	when := time.Now().Add(time.Hour).Format(time.RFC3339)
	if code, _ := send(map[string]any{"mode": "sync", "scheduledAt": when}); code != http.StatusBadRequest {
		t.Fatalf("sync + scheduledAt must be rejected, got %d", code)
	}
	if code, _ := send(map[string]any{"scheduledAt": "tomorrow"}); code != http.StatusBadRequest {
		t.Fatalf("invalid scheduledAt must be rejected, got %d", code)
	}

	// scheduledAt alone implies async and parks the mail
	code, body := send(map[string]any{"scheduledAt": when, "idempotencyKey": "settle-1"})
	if code != http.StatusOK {
		t.Fatalf("scheduled send failed: %d %v", code, body)
	}
	data := body["data"].(map[string]any)
	id := data["id"].(string)
	if data["status"] != msgStatusPending || data["scheduledAt"] == nil {
		t.Fatalf("unexpected scheduled send response: %v", data)
	}

	// Status lookup is scoped to the owning application
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/send/"+id, nil, nil, photolib)
	if rec.Code != http.StatusOK || body["data"].(map[string]any)["status"] != msgStatusPending {
		t.Fatalf("status lookup failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		path := "/api/v1/send/" + id
		if method == http.MethodPost {
			path += "/cancel"
		}
		if rec, _ := doJSON(t, handler, method, path, nil, nil, deplyt); rec.Code != http.StatusNotFound {
			t.Fatalf("other app %s %s must get 404, got %d", method, path, rec.Code)
		}
	}

	rec, body = doJSON(t, handler, http.MethodPost, "/api/v1/send/"+id+"/cancel", nil, nil, photolib)
	if rec.Code != http.StatusOK || body["data"].(map[string]any)["status"] != msgStatusCanceled {
		t.Fatalf("app cancel failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/send/"+id+"/cancel", nil, nil, photolib); rec.Code != http.StatusConflict {
		t.Fatalf("second app cancel should be 409, got %d", rec.Code)
	}

	// A scheduledAt that is already due is delivered right away
	code, body = send(map[string]any{"scheduledAt": time.Now().Add(-time.Minute).Format(time.RFC3339)})
	if code != http.StatusOK {
		t.Fatalf("due scheduled send failed: %d %v", code, body)
	}
	if _, has := body["data"].(map[string]any)["scheduledAt"]; has {
		t.Fatalf("due send should not be reported as scheduled: %v", body)
	}
	waitFor(t, "immediate async delivery", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sent == 1
	})
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.messages) != 2 {
		t.Fatalf("expected 2 stored messages, got %d", len(store.messages))
	}
}

func TestScheduledComposeExtendsAttachmentLinkLifetime(t *testing.T) {
	storage := newFakeObjectStorage(false) // OSS presign: 7-day cap
	svc, handler, _ := newTestMailEnvWithStorage(t, nil, storage)
	admin := injectSession(svc, sessionUser{ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true, Permissions: []string{permCompose, permAdmin}})
	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "notice@example.test", "password": "pwd", "security": "SSL",
	}, admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add provider failed: %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{"ttlMinutes": 1440, "maxFileMb": 1}, admin, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("set TTL failed: %d", rec.Code)
	}
	rec, up := doMultipartUpload(t, handler, "/api/v1/attachments", "file", "排班表.pdf", "application/pdf", []byte("%PDF-1.4\nx\n"), admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	attID := up["data"].(map[string]any)["attachment"].(map[string]any)["id"]

	compose := func(at time.Time) *http.Response {
		rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/compose/send", map[string]any{
			"subject":       "排班表",
			"body":          "见附件",
			"format":        "text",
			"recipients":    []map[string]string{{"email": "a@example.test"}},
			"attachmentIds": []any{attID},
			"scheduledAt":   at.Format(time.RFC3339),
		}, admin, nil)
		return rec.Result()
	}

	// 2 days ahead: link must stay valid for the full 24h after the planned send time
	if res := compose(time.Now().Add(48 * time.Hour)); res.StatusCode != http.StatusOK {
		t.Fatalf("scheduled compose with attachment failed: %d", res.StatusCode)
	}
	storage.mu.Lock()
	signed := storage.lastSignTTL
	storage.mu.Unlock()
	if signed < 71*time.Hour || signed > 72*time.Hour {
		t.Fatalf("expected ~72h signed TTL (24h + 48h delay), got %v", signed)
	}

	// 6.5 days ahead + 24h TTL exceeds the 7-day OSS presign cap
	res := compose(time.Now().Add(156 * time.Hour))
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("schedule beyond signing cap must be rejected, got %d", res.StatusCode)
	}
}
