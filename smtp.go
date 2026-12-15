package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"sync"
	"time"
)

const (
	driverSMTP = "SMTP"

	securitySSL      = "SSL"
	securitySTARTTLS = "STARTTLS"
	securityNone     = "NONE"

	envFallbackLabel = "服务器 .env 兜底配置"
)

type inlineImage struct {
	ContentID   string `json:"contentId"`
	ContentType string `json:"contentType"`
	Data        []byte `json:"-"`
	DataBase64  string `json:"dataBase64,omitempty"`
}

type outgoingMail struct {
	To           string
	ToName       string
	FromName     string
	Subject      string
	HTML         string
	PlainText    string
	InlineImages []inlineImage
}

type smtpServer struct {
	ID              int64 // 0 for .env fallback
	Name            string
	Driver          string
	Host            string
	Port            int
	Username        string
	Password        string
	FromAddress     string
	FromName        string
	ReplyTo         string
	CCAddresses     []string
	Security        string
	RateLimitPerMin int
	Problem         string
}

func (s smtpServer) sender() string {
	if strings.TrimSpace(s.FromAddress) != "" {
		return strings.TrimSpace(s.FromAddress)
	}
	return strings.TrimSpace(s.Username)
}

func (s smtpServer) label() string {
	return "「" + s.Name + "」"
}

type deliveryError struct {
	Message         string
	Cause           error
	FallbackAllowed bool
}

func (e *deliveryError) Error() string {
	return e.Message
}

func (e *deliveryError) Unwrap() error {
	return e.Cause
}

type deliveryResult struct {
	ProviderID   int64
	ProviderName string
	FromAddress  string
}

type smtpTransportFunc func(ctx context.Context, srv smtpServer, cfg config, m outgoingMail) error

type mailDispatcher struct {
	cfg       config
	store     mailStore
	cipher    *secretCipher
	logger    *slog.Logger
	transport smtpTransportFunc

	rateMu      sync.Mutex
	rateWindows map[int64][]time.Time
}

func newMailDispatcher(cfg config, store mailStore, cipher *secretCipher, logger *slog.Logger) *mailDispatcher {
	return &mailDispatcher{
		cfg:         cfg,
		store:       store,
		cipher:      cipher,
		logger:      logger,
		transport:   sendViaSMTP,
		rateWindows: make(map[int64][]time.Time),
	}
}

func (d *mailDispatcher) configured(ctx context.Context) bool {
	if d.cfg.envFallback != nil {
		return true
	}
	count, err := d.store.CountEnabledProviders(ctx)
	if err != nil {
		d.logger.Warn("读取启用的发信服务商数量失败", "error", err)
		return false
	}
	return count > 0
}

func (d *mailDispatcher) primaryFromAddress(ctx context.Context) (string, int) {
	routes := d.routes(ctx)
	if len(routes) == 0 {
		return "", 0
	}
	return routes[0].sender(), len(routes)
}

func (d *mailDispatcher) routes(ctx context.Context) []smtpServer {
	var routes []smtpServer
	providers, err := d.store.ListEnabledProviders(ctx)
	if err != nil {
		d.logger.Warn("读取数据库发信服务商失败，回退至 .env 配置", "error", err)
	} else {
		for _, p := range providers {
			routes = append(routes, d.toServer(p))
		}
	}
	if d.cfg.envFallback != nil {
		fb := d.cfg.envFallback
		routes = append(routes, smtpServer{
			ID:          0,
			Name:        envFallbackLabel,
			Driver:      driverSMTP,
			Host:        fb.Host,
			Port:        fb.Port,
			Username:    fb.Username,
			Password:    fb.Password,
			FromAddress: fb.FromAddress,
			FromName:    fb.FromName,
			Security:    fb.Security,
		})
	}
	return routes
}

func (d *mailDispatcher) toServer(p mailProviderRecord) smtpServer {
	pwd, err := d.cipher.open(p.PasswordSecret)
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	return smtpServer{
		ID:              p.ID,
		Name:            p.Name,
		Driver:          p.Driver,
		Host:            p.Host,
		Port:            p.Port,
		Username:        p.Username,
		Password:        pwd,
		FromAddress:     p.FromAddress,
		FromName:        p.FromName,
		ReplyTo:         p.ReplyTo,
		CCAddresses:     p.CCAddresses,
		Security:        p.Security,
		RateLimitPerMin: p.RateLimitPerMin,
		Problem:         problem,
	}
}

func (d *mailDispatcher) allowProviderRate(srv smtpServer) bool {
	if srv.ID == 0 || srv.RateLimitPerMin <= 0 {
		return true
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	d.rateMu.Lock()
	defer d.rateMu.Unlock()
	prev := d.rateWindows[srv.ID]
	kept := prev[:0]
	for _, ts := range prev {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= srv.RateLimitPerMin {
		d.rateWindows[srv.ID] = kept
		return false
	}
	d.rateWindows[srv.ID] = append(kept, now)
	return true
}

type providerFailure struct {
	label   string
	message string
}

func (d *mailDispatcher) send(ctx context.Context, m outgoingMail) (deliveryResult, error) {
	routes := d.routes(ctx)
	if len(routes) == 0 {
		return deliveryResult{}, &deliveryError{
			Message:         "邮件服务未配置发信服务商：请在 PhotolibMail 控制台「发信服务商」添加 SMTP 邮箱，或在 .env 中配置兜底 SMTP",
			FallbackAllowed: true,
		}
	}
	var failures []providerFailure
	var lastErr error
	for i, srv := range routes {
		if !d.allowProviderRate(srv) {
			msg := fmt.Sprintf("达到单服务商每分钟发信上限（%d 封/分）", srv.RateLimitPerMin)
			failures = append(failures, providerFailure{label: srv.label(), message: msg})
			lastErr = &deliveryError{Message: msg, FallbackAllowed: true}
			continue
		}
		err := d.sendSingle(ctx, srv, m)
		if err == nil {
			if srv.ID > 0 {
				_ = d.store.RecordProviderSuccess(ctx, srv.ID, time.Now())
			}
			if i > 0 {
				d.logger.Warn("前序发信服务商失败，已顺延成功", "failedCount", i, "provider", srv.Name)
			}
			return deliveryResult{
				ProviderID:   srv.ID,
				ProviderName: srv.Name,
				FromAddress:  srv.sender(),
			}, nil
		}
		var derr *deliveryError
		if errors.As(err, &derr) {
			lastErr = derr
			failures = append(failures, providerFailure{label: srv.label(), message: derr.Message})
			if !derr.FallbackAllowed {
				return deliveryResult{}, &deliveryError{
					Message:         summarizeFailures(len(routes), failures, false),
					Cause:           derr,
					FallbackAllowed: false,
				}
			}
			if srv.ID > 0 {
				_ = d.store.RecordProviderFailure(ctx, srv.ID, time.Now(), clipString(derr.Message, 500))
			}
			d.logger.Warn("发信服务商发送失败，准备顺延", "provider", srv.Name, "attempt", i+1, "total", len(routes), "error", derr.Message)
		} else {
			lastErr = err
			failures = append(failures, providerFailure{label: srv.label(), message: err.Error()})
			if srv.ID > 0 {
				_ = d.store.RecordProviderFailure(ctx, srv.ID, time.Now(), clipString(err.Error(), 500))
			}
		}
	}
	return deliveryResult{}, &deliveryError{
		Message:         summarizeFailures(len(routes), failures, true),
		Cause:           lastErr,
		FallbackAllowed: true,
	}
}

// sendVia tests a single configured provider without falling back to others.
func (d *mailDispatcher) sendVia(ctx context.Context, providerID int64, m outgoingMail) (deliveryResult, error) {
	p, err := d.store.GetProvider(ctx, providerID)
	if err != nil {
		return deliveryResult{}, err
	}
	srv := d.toServer(p)
	if err := d.sendSingle(ctx, srv, m); err != nil {
		var derr *deliveryError
		if errors.As(err, &derr) && derr.FallbackAllowed {
			_ = d.store.RecordProviderFailure(ctx, srv.ID, time.Now(), clipString(derr.Message, 500))
		}
		return deliveryResult{}, err
	}
	_ = d.store.RecordProviderSuccess(ctx, srv.ID, time.Now())
	return deliveryResult{
		ProviderID:   srv.ID,
		ProviderName: srv.Name,
		FromAddress:  srv.sender(),
	}, nil
}

func (d *mailDispatcher) sendSingle(ctx context.Context, srv smtpServer, m outgoingMail) error {
	if srv.Problem != "" {
		return &deliveryError{Message: srv.Problem, FallbackAllowed: true}
	}
	if !isValidMailbox(m.To) {
		return &deliveryError{Message: "收件邮箱格式不正确：" + clipString(m.To, 120), FallbackAllowed: false}
	}
	return d.transport(ctx, srv, d.cfg, m)
}

func summarizeFailures(total int, failures []providerFailure, exhausted bool) string {
	if total == 1 && len(failures) == 1 {
		return failures[0].message
	}
	var b strings.Builder
	if exhausted {
		fmt.Fprintf(&b, "全部 %d 个发信服务商均未能发出：", total)
	} else {
		b.WriteString("邮件未发出：")
	}
	for i, f := range failures {
		if i > 0 {
			b.WriteString("；")
		}
		b.WriteString(clipString(f.label+f.message, 240))
	}
	return clipString(b.String(), 900)
}

func sendViaSMTP(ctx context.Context, srv smtpServer, cfg config, m outgoingMail) error {
	rawMsg, envelopeRecipients, err := buildMIMEMessage(srv, m)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(strings.TrimSpace(srv.Host), fmt.Sprintf("%d", srv.Port))
	dialer := &net.Dialer{Timeout: cfg.connectTimeout}
	var conn net.Conn
	if srv.Security == securitySSL {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: strings.TrimSpace(srv.Host), MinVersion: tls.VersionTLS12},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return &deliveryError{Message: describeDialError(err, srv), Cause: err, FallbackAllowed: true}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(cfg.connectTimeout + cfg.readTimeout))

	client, err := smtp.NewClient(conn, strings.TrimSpace(srv.Host))
	if err != nil {
		return &deliveryError{Message: describeSMTPError(err, srv, "连接握手"), Cause: err, FallbackAllowed: true}
	}
	defer client.Close()

	if srv.Security == securitySTARTTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return &deliveryError{Message: fmt.Sprintf("SMTP 服务器 %s 不支持 STARTTLS，请检查端口与加密方式", addr), FallbackAllowed: true}
		}
		if err := client.StartTLS(&tls.Config{ServerName: strings.TrimSpace(srv.Host), MinVersion: tls.VersionTLS12}); err != nil {
			return &deliveryError{Message: describeSMTPError(err, srv, "STARTTLS 加密握手"), Cause: err, FallbackAllowed: true}
		}
	}

	if ok, mechanisms := client.Extension("AUTH"); ok && strings.TrimSpace(srv.Username) != "" {
		var auth smtp.Auth
		upperMech := strings.ToUpper(mechanisms)
		if strings.Contains(upperMech, "PLAIN") {
			auth = smtp.PlainAuth("", strings.TrimSpace(srv.Username), srv.Password, strings.TrimSpace(srv.Host))
		} else {
			auth = &loginAuth{username: strings.TrimSpace(srv.Username), password: srv.Password}
		}
		if err := client.Auth(auth); err != nil {
			// Some servers advertise PLAIN but prefer LOGIN; retry once with LOGIN when PLAIN fails.
			if strings.Contains(upperMech, "LOGIN") && strings.Contains(upperMech, "PLAIN") {
				if retryErr := client.Auth(&loginAuth{username: strings.TrimSpace(srv.Username), password: srv.Password}); retryErr == nil {
					err = nil
				}
			}
			if err != nil {
				return &deliveryError{Message: describeAuthError(err), Cause: err, FallbackAllowed: true}
			}
		}
	}

	if err := client.Mail(srv.sender()); err != nil {
		return &deliveryError{
			Message:         fmt.Sprintf("发件地址 %s 被服务器拒绝：%s（有的服务商要求发件地址与登录名一致或提前在后台验证）", srv.sender(), clipString(err.Error(), 240)),
			Cause:           err,
			FallbackAllowed: true,
		}
	}
	for _, rcpt := range envelopeRecipients {
		if err := client.Rcpt(rcpt); err != nil {
			return &deliveryError{
				Message:         fmt.Sprintf("收件地址 %s 被邮件服务器拒收：%s", rcpt, clipString(err.Error(), 240)),
				Cause:           err,
				FallbackAllowed: true,
			}
		}
	}
	writer, err := client.Data()
	if err != nil {
		return &deliveryError{Message: describeSMTPError(err, srv, "写入邮件内容"), Cause: err, FallbackAllowed: true}
	}
	if _, err := writer.Write(rawMsg); err != nil {
		_ = writer.Close()
		return &deliveryError{Message: describeSMTPError(err, srv, "传输邮件正文"), Cause: err, FallbackAllowed: true}
	}
	if err := writer.Close(); err != nil {
		return &deliveryError{Message: describeSMTPError(err, srv, "提交邮件"), Cause: err, FallbackAllowed: true}
	}
	_ = client.Quit()
	return nil
}

type loginAuth struct {
	username string
	password string
}

func (a *loginAuth) Start(_ *smtp.ServerInfo) (string, []byte, error) {
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "user"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "pass"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected LOGIN prompt: %s", prompt)
	}
}

func buildMIMEMessage(srv smtpServer, m outgoingMail) ([]byte, []string, error) {
	sender := srv.sender()
	if !isValidMailbox(sender) {
		return nil, nil, &deliveryError{Message: "发件地址无效：" + sender, FallbackAllowed: true}
	}
	toAddr := strings.TrimSpace(m.To)
	if !isValidMailbox(toAddr) {
		return nil, nil, &deliveryError{Message: "收件邮箱格式不正确：" + toAddr, FallbackAllowed: false}
	}
	fromName := strings.TrimSpace(srv.FromName)
	if fromName == "" {
		fromName = strings.TrimSpace(m.FromName)
	}
	cc := effectiveCC(srv.CCAddresses, toAddr)
	envelope := append([]string{toAddr}, cc...)

	var buf bytes.Buffer
	writeHeader := func(k, v string) {
		buf.WriteString(k)
		buf.WriteString(": ")
		buf.WriteString(v)
		buf.WriteString("\r\n")
	}
	writeHeader("From", formatAddress(fromName, sender))
	writeHeader("To", formatAddress(strings.TrimSpace(m.ToName), toAddr))
	if len(cc) > 0 {
		writeHeader("Cc", strings.Join(cc, ", "))
	}
	if rt := strings.TrimSpace(srv.ReplyTo); rt != "" && isValidMailbox(rt) {
		writeHeader("Reply-To", rt)
	}
	subject := strings.TrimSpace(lineBreakPattern.ReplaceAllString(m.Subject, " "))
	writeHeader("Subject", mime.BEncoding.Encode("UTF-8", subject))
	writeHeader("Date", time.Now().Format(time.RFC1123Z))
	writeHeader("Message-ID", generateMessageID(sender))
	writeHeader("MIME-Version", "1.0")

	altBoundary := "alt-" + randomBoundary()
	hasInline := len(m.InlineImages) > 0
	var relBoundary string
	if hasInline {
		relBoundary = "rel-" + randomBoundary()
		writeHeader("Content-Type", fmt.Sprintf(`multipart/related; boundary="%s"`, relBoundary))
		buf.WriteString("\r\n")
		fmt.Fprintf(&buf, "--%s\r\n", relBoundary)
		fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", altBoundary)
	} else {
		writeHeader("Content-Type", fmt.Sprintf(`multipart/alternative; boundary="%s"`, altBoundary))
		buf.WriteString("\r\n")
	}

	plain := m.PlainText
	if strings.TrimSpace(plain) == "" {
		plain = htmlToPlainText(m.HTML)
	}
	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	buf.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&buf, []byte(plain))
	buf.WriteString("\r\n")

	fmt.Fprintf(&buf, "--%s\r\n", altBoundary)
	buf.WriteString("Content-Type: text/html; charset=UTF-8\r\n")
	buf.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
	writeBase64Wrapped(&buf, []byte(m.HTML))
	buf.WriteString("\r\n")
	fmt.Fprintf(&buf, "--%s--\r\n", altBoundary)

	if hasInline {
		for _, img := range m.InlineImages {
			if len(img.Data) == 0 || strings.TrimSpace(img.ContentID) == "" {
				continue
			}
			ct := strings.TrimSpace(img.ContentType)
			if ct == "" {
				ct = "image/png"
			}
			cid := strings.Trim(strings.TrimSpace(img.ContentID), "<>")
			fmt.Fprintf(&buf, "--%s\r\n", relBoundary)
			fmt.Fprintf(&buf, "Content-Type: %s\r\n", ct)
			buf.WriteString("Content-Transfer-Encoding: base64\r\n")
			fmt.Fprintf(&buf, "Content-ID: <%s>\r\n", cid)
			fmt.Fprintf(&buf, "Content-Disposition: inline; filename=\"%s\"\r\n\r\n", cid)
			writeBase64Wrapped(&buf, img.Data)
			buf.WriteString("\r\n")
		}
		fmt.Fprintf(&buf, "--%s--\r\n", relBoundary)
	}

	return buf.Bytes(), envelope, nil
}

func formatAddress(name, address string) string {
	clean := strings.TrimSpace(lineBreakPattern.ReplaceAllString(name, " "))
	if clean == "" {
		return "<" + address + ">"
	}
	return fmt.Sprintf("%s <%s>", mime.BEncoding.Encode("UTF-8", clean), address)
}

func generateMessageID(sender string) string {
	domain := "photolib-mail.local"
	if _, d, ok := strings.Cut(sender, "@"); ok && strings.TrimSpace(d) != "" {
		domain = strings.TrimSpace(d)
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), randomBoundary(), domain)
}

func randomBoundary() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func writeBase64Wrapped(buf *bytes.Buffer, data []byte) {
	encoded := base64.StdEncoding.EncodeToString(data)
	for len(encoded) > 76 {
		buf.WriteString(encoded[:76])
		buf.WriteString("\r\n")
		encoded = encoded[76:]
	}
	if len(encoded) > 0 {
		buf.WriteString(encoded)
		buf.WriteString("\r\n")
	}
}

func effectiveCC(raw []string, to string) []string {
	if len(raw) == 0 {
		return nil
	}
	normTo := strings.ToLower(strings.TrimSpace(to))
	seen := make(map[string]bool)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		email := strings.TrimSpace(item)
		if email == "" || !isValidMailbox(email) {
			continue
		}
		key := strings.ToLower(email)
		if key == normTo || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, email)
	}
	return out
}

func isValidMailbox(value string) bool {
	v := strings.TrimSpace(value)
	if v == "" || strings.ContainsAny(v, "\r\n") || !strings.Contains(v, "@") {
		return false
	}
	addr, err := mail.ParseAddress(v)
	if err != nil {
		return false
	}
	return addr.Address == v && strings.Contains(strings.SplitN(v, "@", 2)[1], ".")
}

func describeDialError(err error, srv smtpServer) string {
	addr := fmt.Sprintf("%s:%d", srv.Host, srv.Port)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "找不到 SMTP 服务器 " + srv.Host + "，请检查服务器地址"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "连接 SMTP 服务器 " + addr + " 超时，请检查地址、端口与防火墙设置"
	}
	return fmt.Sprintf("连不上 SMTP 服务器 %s（%s），请检查端口与 SSL/STARTTLS 配置", addr, clipString(err.Error(), 180))
}

func describeAuthError(err error) string {
	var tpErr *textproto.Error
	if errors.As(err, &tpErr) {
		return fmt.Sprintf("邮箱登录失败（服务器返回 %d %s）：请检查 SMTP 登录名、密码/授权码或服务商安全设置", tpErr.Code, clipString(tpErr.Msg, 200))
	}
	return "邮箱登录失败（" + clipString(err.Error(), 220) + "）：请检查 SMTP 登录名或授权码"
}

func describeSMTPError(err error, srv smtpServer, stage string) string {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fmt.Sprintf("SMTP 服务器 %s:%d 在%s阶段超时", srv.Host, srv.Port, stage)
	}
	return fmt.Sprintf("%s失败：%s", stage, clipString(err.Error(), 240))
}

func clipString(v string, max int) string {
	s := strings.TrimSpace(lineBreakPattern.ReplaceAllString(v, " "))
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}
