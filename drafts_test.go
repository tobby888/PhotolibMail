package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestComposeDraftsStoredInOSS(t *testing.T) {
	storage := newFakeObjectStorage(false)
	svc, handler, store := newTestMailEnvWithStorage(t, nil, storage)
	minister := injectSession(svc, sessionUser{ID: "2", Username: "minister", DisplayName: "李部长", Permissions: []string{permCompose}})
	other := injectSession(svc, sessionUser{ID: "3", Username: "other", DisplayName: "张部长", Permissions: []string{permCompose}})

	draft := map[string]any{
		"subject":    "周五例会通知",
		"body":       "<p>请准时参加</p>",
		"format":     "html",
		"wrapLayout": true,
		"recipients": []map[string]string{
			{"email": "chen@example.test", "name": "陈同学", "source": "members"},
			{"email": "CHEN@example.test", "name": "重复"},
			{"email": "guest@example.test", "name": "", "source": "manual"},
		},
		"attachmentIds": []int64{7, 7, 9},
	}
	rec, body := doJSON(t, handler, http.MethodPost, "/api/v1/drafts", draft, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create draft failed: %d %s", rec.Code, rec.Body.String())
	}
	meta := body["data"].(map[string]any)
	id := int64(meta["id"].(float64))
	if meta["subject"] != "周五例会通知" || meta["recipientCount"].(float64) != 2 || meta["attachmentCount"].(float64) != 2 {
		t.Fatalf("unexpected draft meta: %v", meta)
	}
	if strings.Contains(rec.Body.String(), "objectKey") || strings.Contains(rec.Body.String(), "drafts/") {
		t.Fatalf("object key must not be exposed: %s", rec.Body.String())
	}

	// Content lives in OSS as JSON under the configured prefix; DB only has the index.
	stored, _ := store.GetDraft(t.Context(), "2", id)
	if !strings.HasPrefix(stored.ObjectKey, storage.Prefix()+"drafts/") || !strings.HasSuffix(stored.ObjectKey, ".json") {
		t.Fatalf("unexpected draft object key: %s", stored.ObjectKey)
	}
	storage.mu.Lock()
	obj, ok := storage.objects[stored.ObjectKey]
	storage.mu.Unlock()
	if !ok || !strings.HasPrefix(obj.ContentType, "application/json") {
		t.Fatalf("draft object not stored in OSS: %v", ok)
	}
	var inOSS draftContent
	if err := json.Unmarshal(obj.Data, &inOSS); err != nil || inOSS.Body != "<p>请准时参加</p>" || len(inOSS.Recipients) != 2 || inOSS.SavedBy != "李部长" {
		t.Fatalf("unexpected OSS draft content: %v %+v", err, inOSS)
	}

	// Load returns the content read back from OSS
	rec, body = doJSON(t, handler, http.MethodGet, fmt.Sprintf("/api/v1/drafts/%d", id), nil, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get draft failed: %d %s", rec.Code, rec.Body.String())
	}
	content := body["data"].(map[string]any)["content"].(map[string]any)
	if content["subject"] != "周五例会通知" || content["wrapLayout"] != true || len(content["recipients"].([]any)) != 2 {
		t.Fatalf("unexpected loaded content: %v", content)
	}

	// Update overwrites the same OSS object
	draft["subject"] = "周五例会通知（改期）"
	draft["recipients"] = []map[string]string{{"email": "li@example.test", "name": "李同学"}}
	rec, body = doJSON(t, handler, http.MethodPut, fmt.Sprintf("/api/v1/drafts/%d", id), draft, minister, nil)
	if rec.Code != http.StatusOK || body["data"].(map[string]any)["recipientCount"].(float64) != 1 {
		t.Fatalf("update draft failed: %d %s", rec.Code, rec.Body.String())
	}
	storage.mu.Lock()
	objCount := len(storage.objects)
	updatedData := string(storage.objects[stored.ObjectKey].Data)
	storage.mu.Unlock()
	if objCount != 1 || !strings.Contains(updatedData, "改期") {
		t.Fatalf("expected update to overwrite single OSS object, objects=%d", objCount)
	}

	// Empty drafts are rejected; drafts are private to their owner
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/drafts", map[string]any{"subject": " ", "body": ""}, minister, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty draft, got %d", rec.Code)
	}
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/drafts", nil, other, nil)
	if rec.Code != http.StatusOK || len(body["data"].([]any)) != 0 {
		t.Fatalf("other user must not list minister's drafts: %s", rec.Body.String())
	}
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		rec, _ = doJSON(t, handler, method, fmt.Sprintf("/api/v1/drafts/%d", id), draft, other, nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("other user %s draft must be 404, got %d", method, rec.Code)
		}
	}

	// Missing OSS content is reported clearly
	storage.mu.Lock()
	saved := storage.objects[stored.ObjectKey]
	delete(storage.objects, stored.ObjectKey)
	storage.mu.Unlock()
	rec, body = doJSON(t, handler, http.MethodGet, fmt.Sprintf("/api/v1/drafts/%d", id), nil, minister, nil)
	if rec.Code != http.StatusNotFound || body["code"] != "DRAFT_CONTENT_MISSING" {
		t.Fatalf("expected DRAFT_CONTENT_MISSING, got %d %v", rec.Code, body)
	}
	storage.mu.Lock()
	storage.objects[stored.ObjectKey] = saved
	storage.mu.Unlock()

	// Delete removes both the OSS object and the index row
	rec, _ = doJSON(t, handler, http.MethodDelete, fmt.Sprintf("/api/v1/drafts/%d", id), nil, minister, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete draft failed: %d %s", rec.Code, rec.Body.String())
	}
	storage.mu.Lock()
	_, still := storage.objects[stored.ObjectKey]
	storage.mu.Unlock()
	if still {
		t.Fatalf("draft object should be removed from OSS")
	}
	rec, body = doJSON(t, handler, http.MethodGet, "/api/v1/drafts", nil, minister, nil)
	if len(body["data"].([]any)) != 0 {
		t.Fatalf("expected empty draft list after delete: %s", rec.Body.String())
	}

	// Without OSS configured, drafts cannot be saved
	noOSS, noOSSHandler, _ := newTestMailEnvWithStorage(t, nil, disabledObjectStorage{})
	c := injectSession(noOSS, sessionUser{ID: "2", Username: "minister", DisplayName: "李部长", Permissions: []string{permCompose}})
	rec, body = doJSON(t, noOSSHandler, http.MethodPost, "/api/v1/drafts", draft, c, nil)
	if rec.Code != http.StatusConflict || body["code"] != "OSS_NOT_CONFIGURED" {
		t.Fatalf("expected OSS_NOT_CONFIGURED without OSS, got %d %v", rec.Code, body)
	}
}
