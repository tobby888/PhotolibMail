package main

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestIdpTemplatesRenderEscapedAndHideSecretsFromSubject(t *testing.T) {
	layoutDef, _ := lookupBuiltinTemplate(templateCodeSharedLayout)
	layout := defaultTemplateHTML(layoutDef)
	brand := defaultBrandSnapshot("camera")

	verify, ok := lookupBuiltinTemplate(templateCodeIdpVerify)
	if !ok || verify.Category != "idp" {
		t.Fatalf("verification template missing or miscategorised: %+v", verify)
	}
	if err := validateRequiredVariables(verify, map[string]string{"code": "123456"}); err == nil {
		t.Fatal("expected expiresMinutes to be required")
	}
	rendered, err := renderByDefinition(verify, layout, verify.DefaultSubject, defaultTemplateHTML(verify), map[string]string{
		"code":           "482913",
		"expiresMinutes": "10",
		"recipientEmail": "new<b>@example.test",
	}, brand, "", renderTargetEmail)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered.HTML, "482913") || !strings.Contains(rendered.PlainText, "482913") {
		t.Fatalf("verification code missing from body: %s", rendered.PlainText)
	}
	if strings.Contains(rendered.Subject, "482913") {
		t.Fatalf("verification code must not appear in the subject (subjects are kept in the mail log): %q", rendered.Subject)
	}
	if strings.Contains(rendered.HTML, "new<b>@") {
		t.Fatal("recipientEmail must be HTML-escaped")
	}
	if strings.Contains(rendered.HTML, "认证中心地址") {
		t.Fatal("optional idpUrl section should be omitted when empty")
	}
	if len(rendered.Warnings) != 0 {
		t.Fatalf("unexpected template warnings: %v", rendered.Warnings)
	}

	reset, ok := lookupBuiltinTemplate(templateCodeIdpReset)
	if !ok || reset.Category != "idp" {
		t.Fatalf("reset template missing or miscategorised: %+v", reset)
	}
	resetURL := "https://auth.example.test/#reset-password?token=abc_DEF-123&x=1"
	rendered, err = renderByDefinition(reset, layout, reset.DefaultSubject, defaultTemplateHTML(reset), map[string]string{
		"recipientName":  "张三",
		"username":       "zhangsan",
		"resetUrl":       resetURL,
		"expiresMinutes": "30",
	}, brand, "", renderTargetEmail)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered.HTML, `href="https://auth.example.test/#reset-password?token=abc_DEF-123&amp;x=1"`) {
		t.Fatalf("reset link not rendered as an escaped href: %s", rendered.HTML)
	}
	if strings.Contains(rendered.Subject, "abc_DEF-123") || !strings.Contains(rendered.Subject, "重置") {
		t.Fatalf("unexpected reset subject: %q", rendered.Subject)
	}
	if len(rendered.Warnings) != 0 {
		t.Fatalf("unexpected template warnings: %v", rendered.Warnings)
	}
}

func TestIdpClientSendsAuthMailWithoutStoringContent(t *testing.T) {
	var mu sync.Mutex
	var delivered []outgoingMail
	svc, handler, store := newTestMailEnv(t, func(_ context.Context, _ smtpServer, _ config, m outgoingMail) error {
		mu.Lock()
		delivered = append(delivered, m)
		mu.Unlock()
		return nil
	})
	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true,
		Permissions: []string{permCompose, permTemplates, permAdmin},
	})
	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "noreply@example.test", "password": "secret", "security": "SSL",
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create provider failed: %d %s", rec.Code, rec.Body.String())
	}
	rec, clientBody := doJSON(t, handler, http.MethodPost, "/api/v1/clients", map[string]any{
		"name":             "PhotolibIdp",
		"clientCode":       "photolib-idp",
		"allowedTemplates": []string{"idp.*"},
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create client failed: %d %s", rec.Code, rec.Body.String())
	}
	auth := map[string]string{"Authorization": "Bearer " + clientBody["data"].(map[string]any)["token"].(string)}

	// This is the exact request shape PhotolibIdp sends.
	storeContent := false
	rec, body := doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":         "sync",
		"to":           "new@example.test",
		"templateCode": templateCodeIdpVerify,
		"variables":    map[string]string{"code": "735102", "expiresMinutes": "10"},
		"storeContent": storeContent,
		"priority":     9,
	}, nil, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("idp send failed: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(delivered) != 1 || !strings.Contains(delivered[0].HTML, "735102") {
		mu.Unlock()
		t.Fatalf("verification mail not delivered with code: %+v", delivered)
	}
	mu.Unlock()

	id := body["data"].(map[string]any)["id"].(string)
	store.mu.Lock()
	var logged mailMessageRecord
	for _, m := range store.messages {
		if m.SourceApp == "photolib-idp" {
			logged = m
		}
	}
	store.mu.Unlock()
	if logged.Status != msgStatusSent || logged.HTMLBody != "" || logged.PlainText != "" {
		t.Fatalf("message %s should be logged as SENT without content, got status=%s html=%d plain=%d",
			id, logged.Status, len(logged.HTMLBody), len(logged.PlainText))
	}
	if strings.Contains(logged.Subject, "735102") {
		t.Fatalf("logged subject leaks the code: %q", logged.Subject)
	}

	// The idp.* scope keeps the IdP token away from other applications' templates.
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":         "sync",
		"to":           "new@example.test",
		"templateCode": templateCodeSettlement,
		"variables":    map[string]string{"recipientName": "a", "periodFrom": "2026-01-01", "periodTo": "2026-01-31"},
	}, nil, auth)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-idp template, got %d", rec.Code)
	}
}
