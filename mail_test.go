package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeStoredObject struct {
	Data        []byte
	ContentType string
}

type fakeObjectStorage struct {
	mu          sync.Mutex
	enabled     bool
	cdnEnabled  bool
	cdnDomain   string
	objects     map[string]fakeStoredObject
	lastSignTTL time.Duration
	signCount   int
}

func newFakeObjectStorage(cdn bool) *fakeObjectStorage {
	domain := ""
	if cdn {
		domain = "https://cdn.example.test"
	}
	return &fakeObjectStorage{
		enabled:    true,
		cdnEnabled: cdn,
		cdnDomain:  domain,
		objects:    make(map[string]fakeStoredObject),
	}
}

func (f *fakeObjectStorage) Enabled() bool     { return f.enabled }
func (f *fakeObjectStorage) CDNEnabled() bool  { return f.cdnEnabled }
func (f *fakeObjectStorage) CDNDomain() string { return f.cdnDomain }
func (f *fakeObjectStorage) Prefix() string    { return "photolib-mail/attachments/" }
func (f *fakeObjectStorage) MaxTTLMinutes() int {
	if f.cdnEnabled {
		return maxCDNTTLMinutes
	}
	return maxOSSTTLMinutes
}

func (f *fakeObjectStorage) PutPrivate(_ context.Context, key string, body io.Reader, size int64, contentType string) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("size mismatch: got %d want %d", len(data), size)
	}
	f.mu.Lock()
	f.objects[key] = fakeStoredObject{Data: data, ContentType: contentType}
	f.mu.Unlock()
	return nil
}

func (f *fakeObjectStorage) SignDownload(_ context.Context, key, fileName string, ttl time.Duration) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastSignTTL = ttl
	f.signCount++
	exp := time.Now().Add(ttl).UTC()
	base := "https://bucket.oss-cn-hangzhou.aliyuncs.com"
	if f.cdnEnabled {
		base = f.cdnDomain
	}
	u := fmt.Sprintf("%s%s?response-content-disposition=%s&expires=%d&seq=%d",
		base,
		encodeOSSPath(key),
		url.QueryEscape(buildAttachmentDisposition(fileName)),
		exp.Unix(),
		f.signCount,
	)
	return u, exp, nil
}

func (f *fakeObjectStorage) GetObject(_ context.Context, key string, maxBytes int64) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	obj, ok := f.objects[key]
	if !ok {
		return nil, errNotFound
	}
	if int64(len(obj.Data)) > maxBytes {
		return nil, errObjectTooLarge
	}
	return bytes.Clone(obj.Data), nil
}

func (f *fakeObjectStorage) Delete(_ context.Context, key string) error {
	f.mu.Lock()
	delete(f.objects, key)
	f.mu.Unlock()
	return nil
}

func newTestMailEnv(t *testing.T, transport smtpTransportFunc) (*mailService, http.Handler, *memoryStore) {
	return newTestMailEnvWithStorage(t, transport, nil)
}

func newTestMailEnvWithStorage(t *testing.T, transport smtpTransportFunc, storage objectStorage) (*mailService, http.Handler, *memoryStore) {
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
	svc := newMailService(cfg, store, storage, logger)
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

func doMultipartUpload(t *testing.T, h http.Handler, path, fieldName, fileName, contentType string, content []byte, cookie *http.Cookie) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fieldName, fileName))
	if contentType != "" {
		hdr.Set("Content-Type", contentType)
	}
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if cookie != nil {
		req.Header.Set("Origin", "https://mail.example.test")
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func TestAliyunCDNTypeASigningAndRichSanitization(t *testing.T) {
	// Validate OSS config security invariants
	if _, err := newObjectStorage(ossConfig{Bucket: "b"}); err == nil {
		t.Fatal("expected error when OSS_REGION is missing")
	}
	if _, err := newObjectStorage(ossConfig{
		Bucket: "b", Region: "cn-hangzhou", AccessKeyID: "id", AccessKeySecret: "sec",
		CDNDomain: "https://cdn.example.com",
	}); err == nil {
		t.Fatal("expected error when OSS_CDN_DOMAIN is set without OSS_CDN_AUTH_KEY")
	}
	if _, err := newObjectStorage(ossConfig{
		Bucket: "b", Region: "cn-hangzhou", ECSRAMRole: "role", AccessKeyID: "id",
	}); err == nil {
		t.Fatal("expected error when both ECS RAM role and static AK are set")
	}

	// Verify Type-A CDN signature matches PhotoLib's AliyunCdnUrlSigner formula
	expiresAt := time.Unix(1700003600, 0).UTC()
	authTTL := 1800 * time.Second
	key := "photolib-mail/attachments/2026/12/abc/活动 安排.pdf"
	signed, err := signAliyunCDNTypeA("https://cdn.example.com", "secretKey123", authTTL, key, "活动 安排.pdf", expiresAt)
	if err != nil {
		t.Fatalf("signAliyunCDNTypeA failed: %v", err)
	}
	encodedPath := encodeOSSPath(key)
	expectedTS := expiresAt.Unix() - 1800
	expectedSum := md5.Sum([]byte(fmt.Sprintf("%s-%d-0-0-%s", encodedPath, expectedTS, "secretKey123")))
	wantAuth := fmt.Sprintf("auth_key=%d-0-0-%s", expectedTS, hex.EncodeToString(expectedSum[:]))
	if !strings.Contains(signed, wantAuth) {
		t.Fatalf("CDN signature mismatch:\n got: %s\nwant: %s", signed, wantAuth)
	}
	if !strings.Contains(signed, "response-content-disposition=attachment") {
		t.Fatalf("expected attachment Content-Disposition in CDN URL: %s", signed)
	}

	// Verify rich HTML sanitization preserves safe rich tags and strips dangerous vectors
	rich := `<h2>通知标题</h2><p><font color="#c0392b">重点内容</font></p><blockquote>引用</blockquote><img src="https://cdn.example.com/a.png" onerror="alert(1)"><img src="data:image/svg+xml;base64,PHN2Zz4="><script>evil()</script><iframe src="https://evil.test"></iframe>`
	clean := sanitizeCustomHTML(rich)
	for _, forbidden := range []string{"<script", "<iframe", "onerror", "data:image/svg"} {
		if strings.Contains(clean, forbidden) {
			t.Fatalf("forbidden content %q survived sanitizer: %s", forbidden, clean)
		}
	}
	for _, want := range []string{"<h2", "color:#c0392b", "<blockquote", `src="https://cdn.example.com/a.png"`} {
		if !strings.Contains(clean, want) {
			t.Fatalf("expected %q in sanitized rich HTML: %s", want, clean)
		}
	}

	// Verify custom-message template renders signature logo + organization name
	def, _ := lookupBuiltinTemplate(templateCodeCustomMessage)
	layoutDef, _ := lookupBuiltinTemplate(templateCodeSharedLayout)
	rendered, err := renderByDefinition(def, defaultTemplateHTML(layoutDef), def.DefaultSubject, defaultTemplateHTML(def), map[string]string{
		"title":         "例会通知",
		"recipientName": "王同学",
		"senderName":    "李部长",
		"sentAt":        "2026-12-15 15:00",
		"bodyHtml":      clean,
	}, defaultBrandSnapshot("camera"), "https://photolib.example.test/#/", renderTargetEmail)
	if err != nil {
		t.Fatalf("render custom.message failed: %v", err)
	}
	if !strings.Contains(rendered.HTML, "cid:brand-logo") || !strings.Contains(rendered.HTML, "PhotoLib") || !strings.Contains(rendered.HTML, "通知标题") {
		t.Fatalf("custom message signature/body missing: %s", rendered.HTML)
	}
}

func TestAttachmentSettingsAdminOnlyAndBounds(t *testing.T) {
	ossOnly := newFakeObjectStorage(false)
	svc, handler, _ := newTestMailEnvWithStorage(t, nil, ossOnly)

	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true,
		Permissions: []string{permCompose, permTemplates, permAdmin},
	})
	ministerCookie := injectSession(svc, sessionUser{
		ID: "2", Username: "minister", DisplayName: "李部长", Admin: false,
		Permissions: []string{permCompose},
	})

	// Minister can read current setting, cannot modify
	rec, getBody := doJSON(t, handler, http.MethodGet, "/api/v1/settings/attachments", nil, ministerCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("minister GET setting failed: %d %s", rec.Code, rec.Body.String())
	}
	if int(getBody["data"].(map[string]any)["maxTtlMinutes"].(float64)) != maxOSSTTLMinutes {
		t.Fatalf("expected OSS max TTL %d, got %v", maxOSSTTLMinutes, getBody)
	}

	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 120, "maxFileMb": 20,
	}, ministerCookie, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("minister PUT setting must be 403, got %d", rec.Code)
	}

	// Admin bounds validation (OSS-only caps at 7 days = 10080 min)
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 4, "maxFileMb": 20,
	}, adminCookie, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for TTL < 5, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 20160, "maxFileMb": 20,
	}, adminCookie, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for TTL > 7d without CDN, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 1440, "maxFileMb": 500,
	}, adminCookie, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for maxFileMb > 200, got %d", rec.Code)
	}

	// Admin valid update persists
	rec, putBody := doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 4320, "maxFileMb": 30,
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin PUT setting failed: %d %s", rec.Code, rec.Body.String())
	}
	data := putBody["data"].(map[string]any)
	if int(data["ttlMinutes"].(float64)) != 4320 || data["ttlLabel"] != "3 天" || int(data["maxFileMb"].(float64)) != 30 {
		t.Fatalf("unexpected saved setting: %v", data)
	}

	// With CDN enabled, 30-day TTL (43200 min) is accepted
	cdnStorage := newFakeObjectStorage(true)
	cdnSvc, cdnHandler, _ := newTestMailEnvWithStorage(t, nil, cdnStorage)
	cdnAdmin := injectSession(cdnSvc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true,
		Permissions: []string{permAdmin},
	})
	rec, cdnPut := doJSON(t, cdnHandler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 43200, "maxFileMb": 100,
	}, cdnAdmin, nil)
	if rec.Code != http.StatusOK || cdnPut["data"].(map[string]any)["ttlLabel"] != "30 天" {
		t.Fatalf("expected 30d CDN TTL accepted: %d %s", rec.Code, rec.Body.String())
	}
}

func TestOSSAttachmentUploadSignDeleteAndRichTextCompose(t *testing.T) {
	storage := newFakeObjectStorage(false)
	var delivered []outgoingMail
	var mu sync.Mutex
	svc, handler, _ := newTestMailEnvWithStorage(t, func(_ context.Context, _ smtpServer, _ config, m outgoingMail) error {
		mu.Lock()
		delivered = append(delivered, m)
		mu.Unlock()
		return nil
	}, storage)
	svc.worker.start(context.Background())
	defer svc.worker.stop()

	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true,
		Permissions: []string{permCompose, permTemplates, permAdmin},
	})
	ministerCookie := injectSession(svc, sessionUser{
		ID: "2", Username: "minister", DisplayName: "李部长", Admin: false,
		Permissions: []string{permCompose},
	})
	otherMinisterCookie := injectSession(svc, sessionUser{
		ID: "3", Username: "other", DisplayName: "张部长", Admin: false,
		Permissions: []string{permCompose},
	})

	// Configure SMTP provider and admin attachment policy (180 min = 3h, max 1 MB)
	rec, _ := doJSON(t, handler, http.MethodPost, "/api/v1/providers", map[string]any{
		"name": "主邮箱", "host": "smtp.example.test", "port": 465,
		"username": "notice@example.test", "password": "pwd", "security": "SSL",
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create provider failed: %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 180, "maxFileMb": 1,
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("set attachment TTL failed: %d", rec.Code)
	}

	// Upload a PDF file as minister #2 -> must be signed with admin's 180-min TTL
	pdfBytes := []byte("%PDF-1.4\nphotolib schedule content\n")
	rec, upBody := doMultipartUpload(t, handler, "/api/v1/attachments", "file", "拍摄排班表.pdf", "application/pdf", pdfBytes, ministerCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload PDF failed: %d %s", rec.Code, rec.Body.String())
	}
	upData := upBody["data"].(map[string]any)
	attObj := upData["attachment"].(map[string]any)
	attID := int64(attObj["id"].(float64))
	if int(upData["ttlMinutes"].(float64)) != 180 || upData["ttlLabel"] != "3 小时" {
		t.Fatalf("expected admin TTL 180m (3 小时), got %v", upData)
	}
	if storage.lastSignTTL != 180*time.Minute {
		t.Fatalf("expected storage signed with 180m, got %v", storage.lastSignTTL)
	}
	if attObj["isImage"] != false {
		t.Fatalf("PDF should not be marked isImage=true")
	}

	// Spoofing Content-Type: image/png with HTML bytes MUST NOT be marked as isImage=true
	rec, spoofBody := doMultipartUpload(t, handler, "/api/v1/attachments", "file", "evil.html", "image/png", []byte("<html><script>alert(1)</script></html>"), ministerCookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload html file failed: %d", rec.Code)
	}
	spoofAtt := spoofBody["data"].(map[string]any)["attachment"].(map[string]any)
	if spoofAtt["isImage"] == true {
		t.Fatalf("spoofed HTML file must not be classified as inline image: %v", spoofAtt)
	}

	// Real PNG bytes ARE classified as isImage=true
	pngHeader := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R'}
	rec, imgBody := doMultipartUpload(t, handler, "/api/v1/attachments", "file", "poster.png", "image/png", pngHeader, ministerCookie)
	if rec.Code != http.StatusOK || imgBody["data"].(map[string]any)["attachment"].(map[string]any)["isImage"] != true {
		t.Fatalf("expected real PNG classified as isImage=true: %d %s", rec.Code, rec.Body.String())
	}
	imgURL := imgBody["data"].(map[string]any)["downloadUrl"].(string)

	// File exceeding admin's 1 MB cap is rejected with 413
	bigBytes := bytes.Repeat([]byte("A"), (1<<20)+128)
	rec, _ = doMultipartUpload(t, handler, "/api/v1/attachments", "file", "too-big.bin", "application/octet-stream", bigBytes, ministerCookie)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for >1MB upload, got %d %s", rec.Code, rec.Body.String())
	}

	// Ownership isolation: other minister cannot sign, attach, or delete minister #2's file
	rec, _ = doJSON(t, handler, http.MethodPost, fmt.Sprintf("/api/v1/attachments/%d/sign", attID), nil, otherMinisterCookie, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other minister sign must be 403, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodDelete, fmt.Sprintf("/api/v1/attachments/%d", attID), nil, otherMinisterCookie, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other minister delete must be 403, got %d", rec.Code)
	}
	rec, _ = doJSON(t, handler, http.MethodPost, "/api/v1/compose/preview", map[string]any{
		"subject": "尝试偷用", "body": "<p>test</p>", "format": "html", "attachmentIds": []int64{attID},
	}, otherMinisterCookie, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("other minister attaching another user's file must be 403, got %d", rec.Code)
	}

	// Admin updates TTL to 2 days (2880m); subsequent compose send MUST use the new 2-day TTL!
	rec, _ = doJSON(t, handler, http.MethodPut, "/api/v1/settings/attachments", map[string]any{
		"ttlMinutes": 2880, "maxFileMb": 10,
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin update TTL failed: %d", rec.Code)
	}

	// Minister sends rich-text email with inline OSS image + OSS attachment card
	rec, batchBody := doJSON(t, handler, http.MethodPost, "/api/v1/compose/send", map[string]any{
		"subject":       "春季拍摄排班与海报",
		"body":          fmt.Sprintf(`<h2>排班说明</h2><p><font color="#c0392b">请下载附件核对时间</font></p><p><img src="%s" alt="poster.png"></p><script>alert(9)</script>`, imgURL),
		"format":        "html",
		"wrapLayout":    true,
		"attachmentIds": []int64{attID},
		"recipients": []map[string]string{
			{"email": "member@example.test", "name": "陈同学"},
		},
	}, ministerCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rich compose send failed: %d %s", rec.Code, rec.Body.String())
	}
	batchID := strconv.FormatInt(int64(batchBody["data"].(map[string]any)["id"].(float64)), 10)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rec, detail := doJSON(t, handler, http.MethodGet, "/api/v1/compose/batches/"+batchID, nil, ministerCookie, nil)
		if rec.Code == http.StatusOK {
			b := detail["data"].(map[string]any)["batch"].(map[string]any)
			if b["status"] == batchStatusCompleted && int(b["sentCount"].(float64)) == 1 {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	mu.Lock()
	if len(delivered) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 delivered rich email, got %d", len(delivered))
	}
	sentHTML := delivered[0].HTML
	mu.Unlock()

	if strings.Contains(sentHTML, "<script") {
		t.Fatalf("script tag leaked into delivered email: %s", sentHTML)
	}
	for _, want := range []string{"排班说明", "color:#c0392b", "相关附件（点击即可下载）", "拍摄排班表.pdf", "链接有效期 2 天", "下载文件", html.EscapeString(imgURL)} {
		if !strings.Contains(sentHTML, want) {
			t.Fatalf("expected %q in delivered email HTML:\n%s", want, sentHTML)
		}
	}
	if storage.lastSignTTL != 2880*time.Minute {
		t.Fatalf("expected compose send to sign with updated admin TTL 2880m, got %v", storage.lastSignTTL)
	}

	// Owner can delete attachment -> removed from both OSS and DB
	objKey := attObj["objectKey"].(string)
	rec, _ = doJSON(t, handler, http.MethodDelete, fmt.Sprintf("/api/v1/attachments/%d", attID), nil, ministerCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete attachment failed: %d %s", rec.Code, rec.Body.String())
	}
	storage.mu.Lock()
	_, stillExists := storage.objects[objKey]
	storage.mu.Unlock()
	if stillExists {
		t.Fatalf("expected deleted attachment object %s removed from OSS", objKey)
	}
}

func TestScopedClientCanReadSharedLayoutAndUseCaseInsensitiveBearer(t *testing.T) {
	svc, handler, _ := newTestMailEnv(t, nil)
	adminCookie := injectSession(svc, sessionUser{
		ID: "1", Username: "admin", DisplayName: "系统管理员", Admin: true,
		Permissions: []string{permAdmin},
	})

	rec, clientBody := doJSON(t, handler, http.MethodPost, "/api/v1/clients", map[string]any{
		"name":             "PhotoLib",
		"clientCode":       "photolib",
		"allowedTemplates": []string{"photolib.*"},
	}, adminCookie, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("create client failed: %d %s", rec.Code, rec.Body.String())
	}
	token := clientBody["data"].(map[string]any)["token"].(string)

	// Scoped photolib.* client can fetch SHARED_LAYOUT and use case-insensitive "bearer "
	rec, layoutBody := doJSON(t, handler, http.MethodGet, "/api/v1/templates/SHARED_LAYOUT", nil, nil,
		map[string]string{"Authorization": "bearer " + token})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected photolib.* client to read SHARED_LAYOUT, got %d %s", rec.Code, rec.Body.String())
	}
	if layoutBody["data"].(map[string]any)["code"] != templateCodeSharedLayout {
		t.Fatalf("unexpected layout response: %v", layoutBody)
	}

	// Still cannot read other app templates (e.g. deplyt.*)
	rec, _ = doJSON(t, handler, http.MethodGet, "/api/v1/templates/"+templateCodeDeplytDeploy, nil, nil,
		map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for deplyt template on photolib client, got %d", rec.Code)
	}
}
