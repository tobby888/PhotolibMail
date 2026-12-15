package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestMailEnv(t *testing.T, transport smtpTransportFunc) (*mailService, http.Handler, *memoryStore) {
	t.Helper()
	store := newMemoryStore()
	cfg, err := parseConfig(map[string]string{
		"MAIL_PUBLIC_URL":     "https://mail.example.test",
		"IDP_PUBLIC_URL":      "https://auth.example.test",
		"IDP_CLIENT_ID":       "photolib-mail",
		"IDP_CLIENT_SECRET":   "super-secret-idp-client-key-123456",
		"MAIL_ENCRYPTION_KEY": "test-aes-gcm-master-key-123456",
		"MAIL_SITE_BASE_URL":  "https://photolib.example.test",
		"MAIL_SEND_INTERVAL":  "0s",
		"MAIL_CONCURRENCY":    "2",
	})
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := newMailService(cfg, store, logger)
	if transport != nil {
		svc.dispatcher.transport = transport
	}
	handler, err := newServerHandler(svc, false)
	if err != nil {
		t.Fatal(err)
	}
	return svc, handler, store
}

func injectSession(svc *mailService, user sessionUser) *http.Cookie {
	sid := randomToken()
	svc.auth.mu.Lock()
	svc.auth.sessions[sid] = authSession{
		user:           user,
		lastVerifiedAt: time.Now(),
		expiresAt:      time.Now().Add(time.Hour),
	}
	svc.auth.mu.Unlock()
	return &http.Cookie{Name: sessionCookieName, Value: sid}
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, cookie *http.Cookie, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if method != http.MethodGet && method != http.MethodHead && cookie != nil {
		req.Header.Set("Origin", "https://mail.example.test")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestCipherAndTemplateRenderingSafety(t *testing.T) {
	c := newSecretCipher("my-secret-passphrase")
	if !c.encrypting() {
		t.Fatal("expected encrypting=true")
	}
	sealed, err := c.seal("smtp-auth-code-999")
	if err != nil || !isEncryptedSecret(sealed) {
		t.Fatalf("seal failed: %v %s", err, sealed)
	}
	opened, err := c.open(sealed)
	if err != nil || opened != "smtp-auth-code-999" {
		t.Fatalf("open failed: %v %s", err, opened)
	}
	wrong := newSecretCipher("wrong-key")
	if _, err := wrong.open(sealed); err == nil {
		t.Fatal("expected decryption failure with wrong key")
	}

	// HTML sanitization strips scripts and javascript: hrefs
	sanitized := sanitizeCustomHTML(`<p style="color:#333;background:url(evil)">你好</p><script>alert(1)</script><a href="javascript:evil()">点我</a><a href="https://example.com">安全链接</a>`)
	if strings.Contains(sanitized, "<script") || strings.Contains(sanitized, "javascript:") || strings.Contains(sanitized, "url(evil)") {
		t.Fatalf("unsafe HTML survived sanitizer: %s", sanitized)
	}
	if !strings.Contains(sanitized, `href="https://example.com"`) {
		t.Fatalf("expected safe link preserved: %s", sanitized)
	}

	// Layout validation requires exactly one {{content}}
	if err := validateSharedLayoutHTML("<html><body>no slot</body></html>"); err == nil {
		t.Fatal("expected error for missing {{content}}")
	}
	if err := validateSharedLayoutHTML("{{content}}{{content}}"); err == nil {
		t.Fatal("expected error for duplicate {{content}}")
	}

	// Render Deplyt deployment template with escaping & conditional sections
	def, _ := lookupBuiltinTemplate(templateCodeDeplytDeploy)
	layoutDef, _ := lookupBuiltinTemplate(templateCodeSharedLayout)
	rendered, err := renderByDefinition(def, defaultTemplateHTML(layoutDef), def.DefaultSubject, defaultTemplateHTML(def), map[string]string{
		"triggerSource": "GitHub Actions 自动部署",
		"formatLabel":   "原生镜像 (Native)",
		"artifactName":  "photolib-native-1.tar.gz",
		"commit":        "abcdef123456",
		"operator":      "<script>ci</script>",
		"deploymentId":  "dep-100",
		"finishedAt":    "2026-12-15 14:00:00",
	}, defaultBrandSnapshot("camera"), "https://photolib.example.test/#/", renderTargetEmail)
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if strings.Contains(rendered.HTML, "<script>ci</script>") {
		t.Fatal("expected operator variable to be HTML-escaped")
	}
	if !strings.Contains(rendered.HTML, "abcdef123456") || strings.Contains(rendered.HTML, "运行编号") {
		t.Fatalf("conditional section handling failed: %s", rendered.HTML)
	}
	if len(rendered.InlineImages) != 1 || rendered.InlineImages[0].ContentID != logoContentID {
		t.Fatalf("expected inline brand logo image, got %d", len(rendered.InlineImages))
	}
}

func TestMultiProviderFailoverOrderingAndRateLimit(t *testing.T) {
	var attempts []string
	var mu sync.Mutex
	failHosts := map[string]bool{"primary.smtp.test": true}

	svc, handler, _ := newTestMailEnv(t, func(_ context.Context, srv smtpServer, _ config, _ outgoingMail) error {
		mu.Lock()
		attempts = append(attempts, srv.Name)
		shouldFail := failHosts[srv.Host]
		mu.Unlock()
		if shouldFail {
			return &deliveryError{Message: "550 quota exceeded", FallbackAllowed: true}
		}
		return nil
	})

	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Email: "admin@example.test", Admin: true,
		Permissions: []string{permCompose, permTemplates, permAdmin},
	})

	// Create primary provider (fails) and backup provider (succeeds, rate limit 1/min)
	rec, p1Body := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name":        "主邮箱",
		"host":        "primary.smtp.test",
		"port":        465,
		"username":    "apikey",
		"password":    "secret-1",
		"fromAddress": "noreply1@example.test",
		"security":    "SSL",
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create provider 1 failed: %d %s", rec.Code, rec.Body.String())
	}
	p1ID := int64(p1Body["data"].(map[string]any)["id"].(float64))

	rec, p2Body := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name":            "备用邮箱",
		"host":            "backup.smtp.test",
		"port":            465,
		"username":        "noreply2@example.test",
		"password":        "secret-2",
		"security":        "SSL",
		"rateLimitPerMin": 1,
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create provider 2 failed: %d %s", rec.Code, rec.Body.String())
	}
	p2ID := int64(p2Body["data"].(map[string]any)["id"].(float64))

	// Create API client for Deplyt
	rec, clientBody := doJSON(t, handler, http.MethodPost, "/api/v1/clients", map[string]any{
		"name":             "Deplyt",
		"clientCode":       "deplyt",
		"allowedTemplates": []string{"deplyt.*"},
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create client failed: %d %s", rec.Code, rec.Body.String())
	}
	token := clientBody["data"].(map[string]any)["token"].(string)
	authHdr := map[string]string{"Authorization": "Bearer " + token}

	// Send via Deplyt template -> primary fails, automatically falls back to backup!
	rec, sendBody := doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":           "sync",
		"idempotencyKey": "deplyt-run-1",
		"to":             "ops@example.test",
		"templateCode":   templateCodeDeplytDeploy,
		"variables": map[string]string{
			"triggerSource": "CI 自动部署",
			"formatLabel":   "JAR (JVM)",
			"artifactName":  "photolib-backend-1.jar",
			"operator":      "CI",
			"deploymentId":  "d-1",
			"finishedAt":    "2026-12-15 14:00:00",
		},
	}, nil, authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("failover send failed: %d %s", rec.Code, rec.Body.String())
	}
	sendData := sendBody["data"].(map[string]any)
	if sendData["providerName"] != "备用邮箱" || sendData["fromAddress"] != "noreply2@example.test" {
		t.Fatalf("unexpected delivery provider: %v", sendData)
	}
	if strings.Join(attempts, ",") != "主邮箱,备用邮箱" {
		t.Fatalf("expected failover order 主邮箱,备用邮箱, got %v", attempts)
	}

	// Idempotency key prevents duplicate delivery
	rec, dedupBody := doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":           "sync",
		"idempotencyKey": "deplyt-run-1",
		"to":             "ops@example.test",
		"templateCode":   templateCodeDeplytDeploy,
		"variables": map[string]string{
			"triggerSource": "CI 自动部署",
			"formatLabel":   "JAR (JVM)",
			"artifactName":  "photolib-backend-1.jar",
			"operator":      "CI",
			"deploymentId":  "d-1",
			"finishedAt":    "2026-12-15 14:00:00",
		},
	}, nil, authHdr)
	if rec.Code != http.StatusOK || dedupBody["data"].(map[string]any)["deduplicated"] != true {
		t.Fatalf("expected deduplicated response: %d %s", rec.Code, rec.Body.String())
	}

	// Deplyt client cannot use photolib templates
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":         "sync",
		"to":           "ops@example.test",
		"templateCode": templateCodeSettlement,
		"variables":    map[string]string{"recipientName": "a", "periodFrom": "2026-01-01", "periodTo": "2026-01-31"},
	}, nil, authHdr)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for disallowed template, got %d", rec.Code)
	}

	// Reorder providers: backup first, primary second; also make primary healthy now
	mu.Lock()
	failHosts["primary.smtp.test"] = false
	attempts = nil
	mu.Unlock()

	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/providers/order", map[string]any{
		"ids": []int64{p2ID, p1ID},
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder providers failed: %d %s", rec.Code, rec.Body.String())
	}

	// Backup has hit rateLimitPerMin=1, so next send seamlessly skips backup and uses primary!
	rec, sendBody2 := doJSON(t, handler, http.MethodPost, "/api/v1/send", map[string]any{
		"mode":         "sync",
		"to":           "ops@example.test",
		"templateCode": templateCodeDeplytSwitch,
		"variables": map[string]string{
			"actionLabel":      "版本切换",
			"formatLabel":      "原生镜像 (Native)",
			"artifactName":     "photolib-native-2.tar.gz",
			"databaseRestored": "未回滚数据库",
			"operator":         "admin",
			"deploymentId":     "d-2",
			"finishedAt":       "2026-12-15 14:05:00",
		},
	}, nil, authHdr)
	if rec.Code != http.StatusOK {
		t.Fatalf("rate-limited failover send failed: %d %s", rec.Code, rec.Body.String())
	}
	if sendBody2["data"].(map[string]any)["providerName"] != "主邮箱" {
		t.Fatalf("expected fallback to 主邮箱 after backup rate limit, got %v", sendBody2)
	}
}

func TestPermissionDelegationAndCustomComposeBatch(t *testing.T) {
	var sentTo []string
	var mu sync.Mutex
	svc, handler, _ := newTestMailEnv(t, func(_ context.Context, _ smtpServer, _ config, m outgoingMail) error {
		mu.Lock()
		sentTo = append(sentTo, m.To)
		mu.Unlock()
		return nil
	})
	svc.worker.start(context.Background())
	defer svc.worker.stop()

	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Email: "admin@example.test", Admin: true,
		Permissions: []string{permCompose, permTemplates, permAdmin},
	})
	ministerCookie := injectSession(svc, sessionUser{
		ID: "2", Username: "minister", DisplayName: "李部长", Email: "minister@example.test", Admin: false,
		Permissions: []string{permCompose},
	})

	// Admin adds a provider
	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "notice@example.test", "password": "pwd", "security": "SSL",
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("add provider failed: %d", rec.Code)
	}

	// Minister CANNOT access providers, clients, or template editing
	for _, path := range []string{"/api/v1/providers", "/api/v1/clients", "/api/v1/console/templates"} {
		rec, _ := doJSON(t, handler, http.MethodGet, path, nil, ministerCookie, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("minister should get 403 for %s, got %d", path, rec.Code)
		}
	}

	// Minister CAN compose and batch-send custom messages using shared layout
	rec, batchBody := doJSON(t, handler, http.MethodPost, "/api/v1/compose/send", map[string]any{
		"subject":    "本周五摄影部例会通知",
		"body":       "各位同学好，\n\n本周五 19:00 请准时参会。",
		"format":     "text",
		"wrapLayout": true,
		"recipients": []map[string]string{
			{"email": "a@example.test", "name": "甲同学"},
			{"email": "b@example.test", "name": "乙同学"},
			{"email": "A@example.test", "name": "重复忽略"},
		},
	}, ministerCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("compose send failed: %d %s", rec.Code, rec.Body.String())
	}
	batchID := strconv.FormatInt(int64(batchBody["data"].(map[string]any)["id"].(float64)), 10)

	// Wait for async worker to deliver both messages
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, detail := doJSON(t, handler, http.MethodGet, "/api/v1/compose/batches/"+batchID, nil, ministerCookie, nil)
		if rec.Code == http.StatusOK {
			b := detail["data"].(map[string]any)["batch"].(map[string]any)
			if b["status"] == batchStatusCompleted && int(b["sentCount"].(float64)) == 2 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	count := len(sentTo)
	mu.Unlock()
	if count != 2 {
		t.Fatalf("expected 2 deduplicated emails sent, got %d (%v)", count, sentTo)
	}
}

func TestRealSMTPWireDeliveryWithInlineLogoAndCC(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var mailFrom string
	var rcpts []string
	var rawData strings.Builder
	done := make(chan struct{})

	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
		writeLine := func(s string) {
			_, _ = rw.WriteString(s + "\r\n")
			_ = rw.Flush()
		}
		writeLine("220 fake.smtp.local ESMTP")
		inData := false
		for {
			line, err := rw.ReadString('\n')
			if err != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					inData = false
					writeLine("250 OK queued")
					continue
				}
				rawData.WriteString(line)
				continue
			}
			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
				writeLine("250-fake.smtp.local")
				writeLine("250 OK")
			case strings.HasPrefix(upper, "MAIL FROM:"):
				mailFrom = trimmed
				writeLine("250 OK")
			case strings.HasPrefix(upper, "RCPT TO:"):
				rcpts = append(rcpts, trimmed)
				writeLine("250 OK")
			case upper == "DATA":
				inData = true
				writeLine("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				writeLine("221 Bye")
				return
			default:
				writeLine("250 OK")
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	srv := smtpServer{
		ID:          1,
		Name:        "本地测试SMTP",
		Host:        host,
		Port:        port,
		Username:    "login-user",
		Password:    "pwd",
		FromAddress: "sender@example.test",
		FromName:    "PhotoLib 通知",
		ReplyTo:     "reply@example.test",
		CCAddresses: []string{"cc1@example.test", "rcpt@example.test"},
		Security:    securityNone,
	}
	cfg := config{connectTimeout: 5 * time.Second, readTimeout: 5 * time.Second}
	err = sendViaSMTP(context.Background(), srv, cfg, outgoingMail{
		To:        "rcpt@example.test",
		ToName:    "收件人",
		Subject:   "中文主题测试",
		HTML:      `<p>正文<img src="cid:brand-logo"></p>`,
		PlainText: "正文",
		InlineImages: []inlineImage{{
			ContentID:   logoContentID,
			ContentType: "image/png",
			Data:        []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a},
		}},
	})
	if err != nil {
		t.Fatalf("sendViaSMTP failed: %v", err)
	}
	<-done
	if !strings.Contains(mailFrom, "<sender@example.test>") {
		t.Fatalf("MAIL FROM should use fromAddress, got %s", mailFrom)
	}
	if len(rcpts) != 2 {
		t.Fatalf("expected 2 RCPT TO (main + deduplicated CC), got %v", rcpts)
	}
	wire := rawData.String()
	for _, want := range []string{"Reply-To: reply@example.test", "Cc: cc1@example.test", "Content-ID: <brand-logo>", "multipart/related"} {
		if !strings.Contains(wire, want) {
			t.Fatalf("expected %q in raw SMTP data:\n%s", want, wire)
		}
	}
	_ = fmt.Sprint()
}
