package main

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"
)

// Opt-in: PMAIL_TEST_MYSQL_DSN must point at an empty, disposable database
// (e.g. "user:pass@tcp(127.0.0.1:3306)/pmail_test?parseTime=true&loc=Asia%2FShanghai").
// The test drops and recreates pmail_batch / pmail_message there.
func TestMySQLScheduledQueueAndColumnMigration(t *testing.T) {
	dsn := os.Getenv("PMAIL_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("PMAIL_TEST_MYSQL_DSN not set")
	}
	ctx := context.Background()
	raw, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Simulate a database created by the previous release (no scheduling columns).
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS pmail_message`,
		`DROP TABLE IF EXISTS pmail_batch`,
		`CREATE TABLE pmail_batch (
			id BIGINT NOT NULL AUTO_INCREMENT, sender_user_id VARCHAR(64) NOT NULL, sender_user_name VARCHAR(100) NOT NULL,
			subject VARCHAR(255) NOT NULL, body_html MEDIUMTEXT NOT NULL, wrap_layout TINYINT(1) NOT NULL DEFAULT 1,
			total_count INT NOT NULL DEFAULT 0, sent_count INT NOT NULL DEFAULT 0, failed_count INT NOT NULL DEFAULT 0,
			status VARCHAR(16) NOT NULL, created_at DATETIME NOT NULL, finished_at DATETIME NULL, PRIMARY KEY (id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		`INSERT INTO pmail_batch (sender_user_id, sender_user_name, subject, body_html, total_count, sent_count, status, created_at, finished_at)
			VALUES ('1', '旧批次', 'legacy', '<p>x</p>', 1, 1, 'COMPLETED', NOW(), NOW())`,
		`CREATE TABLE pmail_message (
			id BIGINT NOT NULL AUTO_INCREMENT, batch_id BIGINT NULL, idempotency_key VARCHAR(128) NULL, source_app VARCHAR(64) NOT NULL,
			sender_user_id VARCHAR(64) NULL, sender_user_name VARCHAR(100) NULL, template_code VARCHAR(64) NULL,
			recipient_email VARCHAR(255) NOT NULL, recipient_name VARCHAR(100) NULL, from_name VARCHAR(100) NULL,
			subject VARCHAR(255) NOT NULL, html_body MEDIUMTEXT NULL, plain_text MEDIUMTEXT NULL, inline_images_json LONGTEXT NULL,
			status VARCHAR(16) NOT NULL, priority INT NOT NULL DEFAULT 5, provider_id BIGINT NULL, provider_name VARCHAR(100) NULL,
			from_address VARCHAR(255) NULL, attempts INT NOT NULL DEFAULT 0, max_attempts INT NOT NULL DEFAULT 3,
			next_attempt_at DATETIME NULL, error_message VARCHAR(1000) NULL, created_at DATETIME NOT NULL,
			sent_at DATETIME NULL, updated_at DATETIME NOT NULL, PRIMARY KEY (id), UNIQUE KEY uk_pmail_msg_idem (idempotency_key),
			KEY idx_pmail_msg_queue (status, next_attempt_at, priority, id)
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
	} {
		if _, err := raw.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("prepare legacy schema: %v", err)
		}
	}

	store, err := openMySQLStore(ctx, dsn) // runs the column migrations
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.migrate(ctx); err != nil { // must be idempotent
		t.Fatalf("second migrate: %v", err)
	}
	legacy, err := store.GetBatch(ctx, 1)
	if err != nil || legacy.ScheduledAt != nil || legacy.CanceledCount != 0 {
		t.Fatalf("legacy batch unreadable after migration: %+v %v", legacy, err)
	}

	when := time.Now().Add(time.Hour).Truncate(time.Second)
	batch, err := store.CreateBatch(ctx, composeBatchRecord{SenderUserID: "2", SenderUserName: "李部长", Subject: "s", BodyHTML: "b", TotalCount: 2, ScheduledAt: &when})
	if err != nil || batch.Status != batchStatusScheduled || batch.ScheduledAt == nil || !batch.ScheduledAt.Equal(when) {
		t.Fatalf("create scheduled batch: %+v %v", batch, err)
	}
	var ids []int64
	for _, email := range []string{"a@example.test", "b@example.test"} {
		m, err := store.InsertMessage(ctx, mailMessageRecord{
			BatchID: &batch.ID, SourceApp: "console", SenderUserID: "2", RecipientEmail: email, Subject: "s",
			HTMLBody: "<p>b</p>", Status: msgStatusPending, Priority: 4, MaxAttempts: 2, NextAttemptAt: &when, ScheduledAt: &when,
		})
		if err != nil || m.ScheduledAt == nil || !m.ScheduledAt.Equal(when) {
			t.Fatalf("insert scheduled message: %+v %v", m, err)
		}
		ids = append(ids, m.ID)
	}
	if b, err := store.RefreshBatchProgress(ctx, batch.ID); err != nil || b.Status != batchStatusScheduled {
		t.Fatalf("refresh should keep SCHEDULED: %+v %v", b, err)
	}

	// Not due yet: the worker query must not claim it
	if claimed, err := store.ClaimPendingMessages(ctx, time.Now(), 10); err != nil || len(claimed) != 0 {
		t.Fatalf("scheduled mail claimed early: %d %v", len(claimed), err)
	}

	// Cancel one message, then the rest of the batch
	m, err := store.CancelPendingMessage(ctx, ids[0], "已取消")
	if err != nil || m.Status != msgStatusCanceled || m.NextAttemptAt != nil {
		t.Fatalf("cancel message: %+v %v", m, err)
	}
	if _, err := store.CancelPendingMessage(ctx, ids[0], "again"); err != errConflict {
		t.Fatalf("second cancel should conflict, got %v", err)
	}
	if b, _ := store.RefreshBatchProgress(ctx, batch.ID); b.Status != batchStatusScheduled || b.CanceledCount != 1 {
		t.Fatalf("partially canceled batch: %+v", b)
	}

	// Once due, the remaining message is claimable
	if claimed, err := store.ClaimPendingMessages(ctx, when.Add(time.Second), 10); err != nil || len(claimed) != 1 || claimed[0].ID != ids[1] {
		t.Fatalf("due scheduled mail not claimed: %+v %v", claimed, err)
	}
	if err := store.MarkMessageSent(ctx, ids[1], deliveryResult{ProviderName: "p"}, time.Now(), false); err != nil {
		t.Fatal(err)
	}
	if b, _ := store.RefreshBatchProgress(ctx, batch.ID); b.Status != batchStatusCompleted || b.SentCount != 1 || b.CanceledCount != 1 {
		t.Fatalf("completed batch: %+v", b)
	}

	// Fully canceled batch
	batch2, _ := store.CreateBatch(ctx, composeBatchRecord{SenderUserID: "2", SenderUserName: "李部长", Subject: "s2", BodyHTML: "b", TotalCount: 1, ScheduledAt: &when})
	if _, err := store.InsertMessage(ctx, mailMessageRecord{BatchID: &batch2.ID, SourceApp: "console", RecipientEmail: "c@example.test", Subject: "s2",
		Status: msgStatusPending, MaxAttempts: 2, NextAttemptAt: &when, ScheduledAt: &when}); err != nil {
		t.Fatal(err)
	}
	if n, err := store.CancelPendingBatchMessages(ctx, batch2.ID, "已取消"); err != nil || n != 1 {
		t.Fatalf("cancel batch: %d %v", n, err)
	}
	if b, _ := store.GetBatch(ctx, batch2.ID); b.Status != batchStatusCanceled || b.CanceledCount != 1 || b.FinishedAt == nil {
		t.Fatalf("fully canceled batch: %+v", b)
	}
}
