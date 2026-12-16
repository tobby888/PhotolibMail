package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxComposeRecipients     = 500
	maxCCAddresses           = 20
	maxClientBodyBytes       = 8 << 20 // 8 MiB (accommodates large settlement/statistics HTML + inline images)
	maxInlineImageBytes      = 4 << 20
	maxAttachmentsPerCompose = 20
)

var (
	hostPattern       = regexp.MustCompile(`^[A-Za-z0-9.\-\[\]:]+$`)
	clientCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{1,63}$`)
)

type mailService struct {
	cfg        config
	store      mailStore
	storage    objectStorage
	cipher     *secretCipher
	branding   *brandCache
	dispatcher *mailDispatcher
	worker     *mailWorker
	auth       *idpAuthenticator
	logger     *slog.Logger
}

// =========================================================================
// Helper: Templates resolution
// =========================================================================

func (s *mailService) currentLayoutHTML(ctx context.Context) (string, storedTemplate, error) {
	def, _ := lookupBuiltinTemplate(templateCodeSharedLayout)
	stored, ok, err := s.store.GetTemplate(ctx, templateCodeSharedLayout)
	if err != nil {
		return "", storedTemplate{}, err
	}
	if ok {
		return stored.HTML, stored, nil
	}
	return defaultTemplateHTML(def), storedTemplate{
		Code:    def.Code,
		Subject: "",
		HTML:    defaultTemplateHTML(def),
		Version: 0,
	}, nil
}

func (s *mailService) currentTemplate(ctx context.Context, code string) (builtinTemplateDef, storedTemplate, error) {
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		return builtinTemplateDef{}, storedTemplate{}, errNotFound
	}
	stored, exists, err := s.store.GetTemplate(ctx, code)
	if err != nil {
		return builtinTemplateDef{}, storedTemplate{}, err
	}
	if exists {
		return def, stored, nil
	}
	return def, storedTemplate{
		Code:       def.Code,
		Subject:    def.DefaultSubject,
		HTML:       defaultTemplateHTML(def),
		Customized: false,
		Version:    0,
	}, nil
}

func (s *mailService) templateDetail(def builtinTemplateDef, stored *storedTemplate) templateDetailView {
	defHTML := defaultTemplateHTML(def)
	subject := def.DefaultSubject
	body := defHTML
	customized := false
	version := 0
	var updatedByName string
	var updatedAt *time.Time
	if stored != nil && stored.Customized {
		subject = stored.Subject
		body = stored.HTML
		customized = true
		version = stored.Version
		updatedByName = stored.UpdatedByName
		t := stored.UpdatedAt
		updatedAt = &t
	}
	return templateDetailView{
		Code:           def.Code,
		Category:       def.Category,
		Name:           def.Name,
		Description:    def.Description,
		IsLayout:       def.IsLayout,
		Subject:        subject,
		HTML:           body,
		DefaultSubject: def.DefaultSubject,
		DefaultHTML:    defHTML,
		Customized:     customized,
		UpdatedByName:  updatedByName,
		UpdatedAt:      updatedAt,
		Version:        version,
		Variables:      def.Variables,
		Warnings:       inspectTemplateWarnings(def, subject, body),
	}
}

// =========================================================================
// Machine-to-Machine Unified Mail API (Bearer / X-Mail-Token)
// =========================================================================

type authenticatedClient struct {
	ID               int64
	Code             string
	Name             string
	AllowedTemplates []string
}

func (c authenticatedClient) allowsTemplate(code string) bool {
	if code == "" || len(c.AllowedTemplates) == 0 {
		return true
	}
	for _, rule := range c.AllowedTemplates {
		r := strings.TrimSpace(rule)
		if r == "" || r == "*" {
			return true
		}
		if strings.HasSuffix(r, "*") {
			if strings.HasPrefix(code, strings.TrimSuffix(r, "*")) {
				return true
			}
		} else if r == code {
			return true
		}
	}
	return false
}

func (s *mailService) requireAppClient(next func(http.ResponseWriter, *http.Request, authenticatedClient)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := extractAPIToken(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "缺少邮件服务访问令牌（Authorization: Bearer <token>）")
			return
		}
		if s.cfg.bootstrapToken != "" && subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.bootstrapToken)) == 1 {
			next(w, r, authenticatedClient{Code: "bootstrap", Name: "引导令牌"})
			return
		}
		rec, ok, err := s.store.FindClientByTokenHash(r.Context(), sha256Hex(token))
		if err != nil {
			s.logger.Error("查询接入应用令牌失败", "error", err)
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "鉴权查询失败")
			return
		}
		if !ok || !rec.Enabled {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "邮件服务访问令牌无效或已被停用")
			return
		}
		go func(id int64) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = s.store.TouchClientLastUsed(ctx, id, time.Now())
		}(rec.ID)
		next(w, r, authenticatedClient{
			ID:               rec.ID,
			Code:             rec.ClientCode,
			Name:             rec.Name,
			AllowedTemplates: rec.AllowedTemplates,
		})
	}
}

func extractAPIToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return strings.TrimSpace(auth[7:])
		}
	}
	return strings.TrimSpace(r.Header.Get("X-Mail-Token"))
}

func (s *mailService) handleAppSendStatus(w http.ResponseWriter, r *http.Request, _ authenticatedClient) {
	fromAddr, count := s.dispatcher.primaryFromAddress(r.Context())
	writeOK(w, map[string]any{
		"configured":    count > 0,
		"fromAddress":   fromAddr,
		"providerCount": count,
		"siteUrl":       s.cfg.siteBaseURL,
	})
}

type sendAPIRequest struct {
	Mode           string            `json:"mode"` // "sync" (default) or "async"; "async" is implied by scheduledAt
	ScheduledAt    string            `json:"scheduledAt"`
	IdempotencyKey string            `json:"idempotencyKey"`
	Priority       int               `json:"priority"`
	To             string            `json:"to"`
	ToName         string            `json:"toName"`
	FromName       string            `json:"fromName"`
	TemplateCode   string            `json:"templateCode"`
	Variables      map[string]string `json:"variables"`
	Subject        string            `json:"subject"`
	HTML           string            `json:"html"`
	PlainText      string            `json:"plainText"`
	WrapLayout     *bool             `json:"wrapLayout"`
	UseBrandLogo   *bool             `json:"useBrandLogo"`
	InlineImages   []inlineImage     `json:"inlineImages"`
	StoreContent   *bool             `json:"storeContent"`
}

func (s *mailService) handleAppSend(w http.ResponseWriter, r *http.Request, client authenticatedClient) {
	var req sendAPIRequest
	if err := readJSONLimited(w, r, &req, maxClientBodyBytes); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	wantsSchedule := strings.TrimSpace(req.ScheduledAt) != ""
	if mode == "" {
		mode = "sync"
		if wantsSchedule {
			mode = "async"
		}
	}
	if mode != "sync" && mode != "async" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "mode 必须是 sync 或 async")
		return
	}
	if wantsSchedule && mode != "async" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "定时发送（scheduledAt）仅支持 async 模式")
		return
	}
	// A due or past scheduledAt means "send now"; a future one parks the mail in the queue.
	scheduledAt, err := resolveSchedule(req.ScheduledAt, time.Now(), true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	to := strings.TrimSpace(req.To)
	if !isValidMailbox(to) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "收件邮箱格式不正确")
		return
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if len(idemKey) > 128 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "idempotencyKey 不能超过 128 个字符")
		return
	}
	if idemKey != "" {
		if existing, found, err := s.store.FindMessageByIdempotencyKey(r.Context(), idemKey); err == nil && found {
			writeOK(w, map[string]any{
				"id":           strconv.FormatInt(existing.ID, 10),
				"status":       existing.Status,
				"fromAddress":  existing.FromAddress,
				"providerName": existing.ProviderName,
				"deduplicated": true,
			})
			return
		}
	}

	brand := s.branding.current(r.Context())
	extraImages, err := decodeRequestImages(req.InlineImages)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	var subject, htmlBody, plainText string
	var images []inlineImage
	templateCode := strings.TrimSpace(req.TemplateCode)

	if templateCode != "" {
		if !client.allowsTemplate(templateCode) {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "当前应用无权使用模板："+templateCode)
			return
		}
		def, tmpl, err := s.currentTemplate(r.Context(), templateCode)
		if errors.Is(err, errNotFound) {
			writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在："+templateCode)
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
			return
		}
		if err := validateRequiredVariables(def, req.Variables); err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		layoutHTML, _, err := s.currentLayoutHTML(r.Context())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共邮件版式失败")
			return
		}
		rendered, err := renderByDefinition(def, layoutHTML, tmpl.Subject, tmpl.HTML, req.Variables, brand, s.cfg.siteBaseURL, renderTargetEmail)
		if err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		subject = rendered.Subject
		htmlBody = rendered.HTML
		plainText = rendered.PlainText
		images = append(images, rendered.InlineImages...)
	} else {
		subject = strings.TrimSpace(lineBreakPattern.ReplaceAllString(req.Subject, " "))
		if subject == "" {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "未指定 templateCode 时必须提供 subject")
			return
		}
		if strings.TrimSpace(req.HTML) == "" && strings.TrimSpace(req.PlainText) == "" {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "未指定 templateCode 时必须提供 html 或 plainText")
			return
		}
		htmlBody = req.HTML
		if strings.TrimSpace(htmlBody) == "" {
			htmlBody = plainTextToHTML(req.PlainText)
		}
		if req.WrapLayout != nil && *req.WrapLayout {
			layoutHTML, _, err := s.currentLayoutHTML(r.Context())
			if err != nil {
				writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共邮件版式失败")
				return
			}
			wrapped := wrapWithLayout(layoutHTML, htmlBody)
			vals := brandingVariables(brand, false)
			if s.cfg.siteBaseURL != "" {
				vals["siteUrl"] = s.cfg.siteBaseURL
			}
			htmlBody = fillTemplate(wrapped, vals, true, map[string]bool{"logo": true})
		}
		plainText = req.PlainText
		if strings.TrimSpace(plainText) == "" {
			plainText = htmlToPlainText(htmlBody)
		}
		useLogo := req.UseBrandLogo != nil && *req.UseBrandLogo
		if (useLogo || strings.Contains(htmlBody, "cid:"+logoContentID)) && !hasImageCID(extraImages, logoContentID) && len(brand.Icon) > 0 {
			images = append(images, inlineImage{
				ContentID:   logoContentID,
				ContentType: brand.ContentType,
				Data:        brand.Icon,
			})
		}
	}
	images = append(images, extraImages...)

	fromName := strings.TrimSpace(req.FromName)
	if fromName == "" {
		fromName = brand.Title
	}
	priority := req.Priority
	if priority <= 0 {
		priority = 5
	}
	if priority > 10 {
		priority = 10
	}
	storeContent := req.StoreContent == nil || *req.StoreContent

	if mode == "async" {
		if !s.dispatcher.configured(r.Context()) {
			writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "邮件服务未配置任何可用发信服务商")
			return
		}
		inlineJSON, err := encodeInlineImages(images)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "序列化内嵌图片失败")
			return
		}
		now := time.Now()
		nextAttempt := now
		if scheduledAt != nil {
			nextAttempt = *scheduledAt
		}
		inserted, err := s.store.InsertMessage(r.Context(), mailMessageRecord{
			IdempotencyKey:   idemKey,
			SourceApp:        client.Code,
			TemplateCode:     templateCode,
			RecipientEmail:   to,
			RecipientName:    strings.TrimSpace(req.ToName),
			FromName:         fromName,
			Subject:          clipString(subject, 250),
			HTMLBody:         htmlBody,
			PlainText:        plainText,
			InlineImagesJSON: inlineJSON,
			Status:           msgStatusPending,
			Priority:         priority,
			MaxAttempts:      3,
			NextAttemptAt:    &nextAttempt,
			ScheduledAt:      scheduledAt,
		})
		if errors.Is(err, errDuplicateKey) && idemKey != "" {
			if existing, found, _ := s.store.FindMessageByIdempotencyKey(r.Context(), idemKey); found {
				writeOK(w, map[string]any{
					"id":           strconv.FormatInt(existing.ID, 10),
					"status":       existing.Status,
					"fromAddress":  existing.FromAddress,
					"providerName": existing.ProviderName,
					"deduplicated": true,
				})
				return
			}
		}
		if err != nil {
			s.logger.Error("异步邮件入队失败", "error", err)
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "邮件入队失败")
			return
		}
		s.worker.wake()
		resp := map[string]any{
			"id":     strconv.FormatInt(inserted.ID, 10),
			"status": inserted.Status,
		}
		if scheduledAt != nil {
			resp["scheduledAt"] = *scheduledAt
		}
		writeOK(w, resp)
		return
	}

	// Synchronous delivery
	storedHTML, storedPlain := htmlBody, plainText
	if !storeContent {
		storedHTML, storedPlain = "", ""
	}
	inserted, err := s.store.InsertMessage(r.Context(), mailMessageRecord{
		IdempotencyKey: idemKey,
		SourceApp:      client.Code,
		TemplateCode:   templateCode,
		RecipientEmail: to,
		RecipientName:  strings.TrimSpace(req.ToName),
		FromName:       fromName,
		Subject:        clipString(subject, 250),
		HTMLBody:       storedHTML,
		PlainText:      storedPlain,
		Status:         msgStatusSending,
		Priority:       priority,
		Attempts:       1,
		MaxAttempts:    1,
	})
	if errors.Is(err, errDuplicateKey) && idemKey != "" {
		if existing, found, _ := s.store.FindMessageByIdempotencyKey(r.Context(), idemKey); found {
			writeOK(w, map[string]any{
				"id":           strconv.FormatInt(existing.ID, 10),
				"status":       existing.Status,
				"fromAddress":  existing.FromAddress,
				"providerName": existing.ProviderName,
				"deduplicated": true,
			})
			return
		}
	}
	if err != nil {
		s.logger.Error("记录同步邮件流水失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "记录发信流水失败")
		return
	}

	res, sendErr := s.dispatcher.send(r.Context(), outgoingMail{
		To:           to,
		ToName:       strings.TrimSpace(req.ToName),
		FromName:     fromName,
		Subject:      subject,
		HTML:         htmlBody,
		PlainText:    plainText,
		InlineImages: images,
	})
	if sendErr != nil {
		_ = s.store.MarkMessageFailedOrRetry(r.Context(), inserted.ID, sendErr.Error(), nil)
		writeError(w, http.StatusBadGateway, "MAIL_DELIVERY_FAILED", sendErr.Error())
		return
	}
	_ = s.store.MarkMessageSent(r.Context(), inserted.ID, res, time.Now(), !storeContent)
	writeOK(w, map[string]any{
		"id":           strconv.FormatInt(inserted.ID, 10),
		"status":       msgStatusSent,
		"fromAddress":  res.FromAddress,
		"providerName": res.ProviderName,
	})
}

func (s *mailService) handleAppGetTemplate(w http.ResponseWriter, r *http.Request, client authenticatedClient) {
	code := r.PathValue("code")
	if code != templateCodeSharedLayout && !client.allowsTemplate(code) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "当前应用无权读取该模板")
		return
	}
	def, tmpl, err := s.currentTemplate(r.Context(), code)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
		return
	}
	layoutHTML, layoutRec, err := s.currentLayoutHTML(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共版式失败")
		return
	}
	writeOK(w, map[string]any{
		"code":          def.Code,
		"subject":       tmpl.Subject,
		"html":          tmpl.HTML,
		"customized":    tmpl.Customized,
		"version":       tmpl.Version,
		"layoutHtml":    layoutHTML,
		"layoutVersion": layoutRec.Version,
	})
}

func (s *mailService) handleAppRenderTemplate(w http.ResponseWriter, r *http.Request, client authenticatedClient) {
	code := r.PathValue("code")
	if !client.allowsTemplate(code) {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "当前应用无权渲染该模板")
		return
	}
	var req struct {
		Variables       map[string]string `json:"variables"`
		Target          string            `json:"target"`
		SubjectOverride *string           `json:"subjectOverride"`
		HTMLOverride    *string           `json:"htmlOverride"`
		LayoutOverride  *string           `json:"layoutOverride"`
	}
	if err := readJSONLimited(w, r, &req, maxClientBodyBytes); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	def, tmpl, err := s.currentTemplate(r.Context(), code)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
		return
	}
	layoutHTML, _, err := s.currentLayoutHTML(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共版式失败")
		return
	}
	subject := tmpl.Subject
	body := tmpl.HTML
	if req.SubjectOverride != nil {
		subject = *req.SubjectOverride
	}
	if req.HTMLOverride != nil {
		body = *req.HTMLOverride
	}
	if req.LayoutOverride != nil && strings.TrimSpace(*req.LayoutOverride) != "" {
		if err := validateSharedLayoutHTML(*req.LayoutOverride); err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		layoutHTML = *req.LayoutOverride
	}
	rendered, err := renderByDefinition(def, layoutHTML, subject, body, req.Variables, s.branding.current(r.Context()), s.cfg.siteBaseURL, req.Target)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	writeOK(w, rendered)
}

func decodeRequestImages(raw []inlineImage) ([]inlineImage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > 10 {
		return nil, errors.New("单封邮件最多附带 10 张内嵌图片")
	}
	out := make([]inlineImage, 0, len(raw))
	for _, img := range raw {
		cid := strings.TrimSpace(img.ContentID)
		if cid == "" {
			return nil, errors.New("内嵌图片缺少 contentId")
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(img.DataBase64))
		if err != nil {
			return nil, errors.New("内嵌图片 Base64 格式无效")
		}
		if len(data) > maxInlineImageBytes {
			return nil, errors.New("单张内嵌图片大小不能超过 4 MiB")
		}
		out = append(out, inlineImage{
			ContentID:   cid,
			ContentType: img.ContentType,
			Data:        data,
		})
	}
	return out, nil
}

func hasImageCID(list []inlineImage, cid string) bool {
	for _, img := range list {
		if strings.EqualFold(strings.TrimSpace(img.ContentID), cid) {
			return true
		}
	}
	return false
}

// =========================================================================
// Console Session & Directory
// =========================================================================

func (s *mailService) handleConsoleSession(w http.ResponseWriter, r *http.Request) {
	brand := s.branding.current(r.Context())
	fromAddr, providerCount := s.dispatcher.primaryFromAddress(r.Context())
	user, ok := s.auth.currentUser(r)
	if !ok {
		writeOK(w, map[string]any{
			"authenticated": false,
			"brandTitle":    brand.Title,
			"brandSlogan":   brand.Slogan,
			"idpUrl":        s.cfg.idpOrigin,
			"photoLibUrl":   s.cfg.photoLibOrigin,
		})
		return
	}
	setting, _ := s.effectiveAttachmentSetting(r.Context())
	writeOK(w, map[string]any{
		"authenticated": true,
		"user":          user,
		"capabilities": map[string]bool{
			"compose":   user.hasPermission(permCompose),
			"templates": user.hasPermission(permTemplates),
			"admin":     user.hasPermission(permAdmin),
		},
		"brandTitle":         brand.Title,
		"brandSlogan":        brand.Slogan,
		"idpUrl":             s.cfg.idpOrigin,
		"photoLibUrl":        s.cfg.photoLibOrigin,
		"configured":         providerCount > 0,
		"fromAddress":        fromAddr,
		"providerCount":      providerCount,
		"ossEnabled":         setting.OSSEnabled,
		"cdnEnabled":         setting.CDNEnabled,
		"attachmentTtlLabel": setting.TTLLabel,
	})
}

func (s *mailService) handleDirectoryUsers(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	users, err := s.auth.listDirectoryUsers(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, "UPSTREAM_ERROR", err.Error())
		return
	}
	writeOK(w, users)
}

// =========================================================================
// Console: Custom Message Composer (Admins & Ministers with mail.compose)
// =========================================================================

type composeRecipient struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

func (s *mailService) handleComposePreview(w http.ResponseWriter, r *http.Request, user sessionUser) {
	var req struct {
		Subject       string  `json:"subject"`
		Body          string  `json:"body"`
		Format        string  `json:"format"` // "text" or "html"
		WrapLayout    *bool   `json:"wrapLayout"`
		RecipientName string  `json:"recipientName"`
		AttachmentIDs []int64 `json:"attachmentIds"`
	}
	if err := readJSONLimited(w, r, &req, 2<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	subject := strings.TrimSpace(lineBreakPattern.ReplaceAllString(req.Subject, " "))
	if subject == "" {
		subject = "自定义消息预览"
	}
	bodyHTML := prepareCustomBodyHTML(req.Body, req.Format)
	if len(req.AttachmentIDs) > 0 {
		signedLinks, status, code, msg := s.resolveComposeAttachments(r.Context(), user, req.AttachmentIDs, false, time.Time{})
		if status != 0 {
			writeError(w, status, code, msg)
			return
		}
		bodyHTML += renderAttachmentsCardHTML(signedLinks)
	}
	wrap := req.WrapLayout == nil || *req.WrapLayout
	rcptName := strings.TrimSpace(req.RecipientName)
	if rcptName == "" {
		rcptName = "示例收件人"
	}
	rendered, err := s.renderCustomMail(r.Context(), subject, bodyHTML, wrap, rcptName, user.DisplayName, time.Now(), renderTargetPreview)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	writeOK(w, map[string]string{
		"subject": rendered.Subject,
		"html":    rendered.HTML,
	})
}

func (s *mailService) handleComposeSend(w http.ResponseWriter, r *http.Request, user sessionUser) {
	if !s.dispatcher.configured(r.Context()) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "尚未配置可用发信服务商，请联系管理员在「发信服务商」中添加 SMTP 账号")
		return
	}
	var req struct {
		Subject       string             `json:"subject"`
		Body          string             `json:"body"`
		Format        string             `json:"format"` // "text" or "html"
		WrapLayout    *bool              `json:"wrapLayout"`
		Recipients    []composeRecipient `json:"recipients"`
		AttachmentIDs []int64            `json:"attachmentIds"`
		ScheduledAt   string             `json:"scheduledAt"` // optional; empty = send now
	}
	if err := readJSONLimited(w, r, &req, 2<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	now := time.Now()
	scheduledAt, err := resolveSchedule(req.ScheduledAt, now, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	sendAt := now
	if scheduledAt != nil {
		sendAt = *scheduledAt
	}
	subject := strings.TrimSpace(lineBreakPattern.ReplaceAllString(req.Subject, " "))
	if subject == "" {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写邮件主题")
		return
	}
	if len([]rune(subject)) > maxTemplateSubject {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("邮件主题最多 %d 个字符", maxTemplateSubject))
		return
	}
	bodyHTML := prepareCustomBodyHTML(req.Body, req.Format)
	if strings.TrimSpace(bodyHTML) == "" && len(req.AttachmentIDs) == 0 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写邮件正文内容或上传附件")
		return
	}
	if len(req.AttachmentIDs) > 0 {
		signedLinks, status, code, msg := s.resolveComposeAttachments(r.Context(), user, req.AttachmentIDs, true, sendAt)
		if status != 0 {
			writeError(w, status, code, msg)
			return
		}
		bodyHTML += renderAttachmentsCardHTML(signedLinks)
	}
	if len(bodyHTML) > maxTemplateHTML {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "邮件正文过长")
		return
	}
	recipients, err := normalizeComposeRecipients(req.Recipients)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	wrap := req.WrapLayout == nil || *req.WrapLayout

	batch, err := s.store.CreateBatch(r.Context(), composeBatchRecord{
		SenderUserID:   user.ID,
		SenderUserName: user.DisplayName,
		Subject:        subject,
		BodyHTML:       bodyHTML,
		WrapLayout:     wrap,
		TotalCount:     len(recipients),
		ScheduledAt:    scheduledAt,
	})
	if err != nil {
		s.logger.Error("创建自定义发信批次失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建发信批次失败")
		return
	}

	brand := s.branding.current(r.Context())
	bid := batch.ID
	for _, rcpt := range recipients {
		rendered, err := s.renderCustomMail(r.Context(), subject, bodyHTML, wrap, rcpt.Name, user.DisplayName, sendAt, renderTargetEmail)
		if err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		inlineJSON, _ := encodeInlineImages(rendered.InlineImages)
		_, err = s.store.InsertMessage(r.Context(), mailMessageRecord{
			BatchID:          &bid,
			SourceApp:        "console",
			SenderUserID:     user.ID,
			SenderUserName:   user.DisplayName,
			TemplateCode:     templateCodeCustomMessage,
			RecipientEmail:   rcpt.Email,
			RecipientName:    rcpt.Name,
			FromName:         brand.Title,
			Subject:          rendered.Subject,
			HTMLBody:         rendered.HTML,
			PlainText:        rendered.PlainText,
			InlineImagesJSON: inlineJSON,
			Status:           msgStatusPending,
			Priority:         4,
			MaxAttempts:      2,
			NextAttemptAt:    &sendAt,
			ScheduledAt:      scheduledAt,
		})
		if err != nil {
			s.logger.Error("写入自定义群发任务失败", "batchId", bid, "email", rcpt.Email, "error", err)
		}
	}
	batch, _ = s.store.RefreshBatchProgress(r.Context(), bid)
	s.worker.wake()
	writeOK(w, batch)
}

func (s *mailService) renderCustomMail(ctx context.Context, subject, bodyHTML string, wrap bool, rcptName, senderName string, sentAt time.Time, target string) (renderedMail, error) {
	brand := s.branding.current(ctx)
	if !wrap {
		plain := htmlToPlainText(bodyHTML)
		return renderedMail{Subject: subject, HTML: bodyHTML, PlainText: plain}, nil
	}
	def, tmpl, err := s.currentTemplate(ctx, templateCodeCustomMessage)
	if err != nil {
		return renderedMail{}, err
	}
	layoutHTML, _, err := s.currentLayoutHTML(ctx)
	if err != nil {
		return renderedMail{}, err
	}
	values := map[string]string{
		"title":         subject,
		"recipientName": rcptName,
		"senderName":    senderName,
		"sentAt":        sentAt.In(scheduleLocation).Format("2006-01-02 15:04"),
		"bodyHtml":      bodyHTML,
	}
	return renderByDefinition(def, layoutHTML, tmpl.Subject, tmpl.HTML, values, brand, s.cfg.siteBaseURL, target)
}

func prepareCustomBodyHTML(raw, format string) string {
	if strings.ToLower(strings.TrimSpace(format)) == "html" {
		return sanitizeCustomHTML(raw)
	}
	return plainTextToHTML(raw)
}

func normalizeComposeRecipients(raw []composeRecipient) ([]composeRecipient, error) {
	if len(raw) == 0 {
		return nil, errors.New("请至少选择或填写一位收件人")
	}
	out := make([]composeRecipient, 0, len(raw))
	seen := make(map[string]bool)
	for _, r := range raw {
		email := strings.TrimSpace(r.Email)
		if email == "" {
			continue
		}
		if !isValidMailbox(email) {
			return nil, errors.New("收件邮箱格式不正确：" + clipString(email, 100))
		}
		key := strings.ToLower(email)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, composeRecipient{
			Email: email,
			Name:  clipString(strings.TrimSpace(r.Name), 100),
		})
		if len(out) > maxComposeRecipients {
			return nil, fmt.Errorf("单次群发最多支持 %d 位收件人", maxComposeRecipients)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("请至少选择或填写一位有效的收件人")
	}
	return out, nil
}

func (s *mailService) handleListBatches(w http.ResponseWriter, r *http.Request, user sessionUser) {
	senderFilter := user.ID
	if user.hasPermission(permAdmin) && r.URL.Query().Get("mine") != "true" {
		senderFilter = ""
	}
	batches, err := s.store.ListBatches(r.Context(), senderFilter, 40)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取发信批次失败")
		return
	}
	writeOK(w, batches)
}

func (s *mailService) handleGetBatch(w http.ResponseWriter, r *http.Request, user sessionUser) {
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
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权查看他人的发信批次")
		return
	}
	bid := batch.ID
	page, err := s.store.ListMessages(r.Context(), messageFilter{BatchID: &bid, Page: 1, PageSize: 100})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取批次投递明细失败")
		return
	}
	writeOK(w, map[string]any{
		"batch":    batch,
		"messages": page.Items,
	})
}

func (s *mailService) handleRetryBatch(w http.ResponseWriter, r *http.Request, user sessionUser) {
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
	if !user.hasPermission(permAdmin) && batch.SenderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权操作他人的发信批次")
		return
	}
	count, err := s.store.RequeueFailedBatchMessages(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "重发失败邮件出错")
		return
	}
	if count > 0 {
		s.worker.wake()
	}
	updated, _ := s.store.GetBatch(r.Context(), id)
	writeOK(w, map[string]any{
		"requeued": count,
		"batch":    updated,
	})
}

// =========================================================================
// Console: Templates Center (requires mail.templates or admin)
// =========================================================================

func (s *mailService) handleConsoleListTemplates(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	storedMap, err := s.store.ListTemplates(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取邮件模板列表失败")
		return
	}
	out := make([]templateDetailView, 0, len(builtinTemplates))
	for _, def := range builtinTemplates {
		if stored, ok := storedMap[def.Code]; ok {
			out = append(out, s.templateDetail(def, &stored))
		} else {
			out = append(out, s.templateDetail(def, nil))
		}
	}
	writeOK(w, out)
}

func (s *mailService) handleConsoleGetTemplate(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	code := r.PathValue("code")
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	stored, exists, err := s.store.GetTemplate(r.Context(), code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
		return
	}
	if exists {
		writeOK(w, s.templateDetail(def, &stored))
	} else {
		writeOK(w, s.templateDetail(def, nil))
	}
}

func (s *mailService) handleConsoleSaveTemplate(w http.ResponseWriter, r *http.Request, user sessionUser) {
	code := r.PathValue("code")
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	var req struct {
		Subject string `json:"subject"`
		HTML    string `json:"html"`
		Version int    `json:"version"`
	}
	if err := readJSONLimited(w, r, &req, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	if def.IsLayout {
		if err := validateSharedLayoutHTML(req.HTML); err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		req.Subject = def.Code
	} else {
		req.Subject = strings.TrimSpace(lineBreakPattern.ReplaceAllString(req.Subject, " "))
		if req.Subject == "" {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写邮件主题")
			return
		}
		if len([]rune(req.Subject)) > maxTemplateSubject {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("邮件主题最多 %d 个字", maxTemplateSubject))
			return
		}
		if strings.TrimSpace(req.HTML) == "" {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写邮件正文 HTML")
			return
		}
		if len(req.HTML) > maxTemplateHTML {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "邮件正文太长（上限 20 万字符）")
			return
		}
	}
	saved, err := s.store.SaveTemplate(r.Context(), code, req.Subject, req.HTML, req.Version, user.ID, user.DisplayName)
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "模板已被其他管理员修改，请刷新后再编辑")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存模板失败")
		return
	}
	writeOK(w, s.templateDetail(def, &saved))
}

func (s *mailService) handleConsoleResetTemplate(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	code := r.PathValue("code")
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	if err := s.store.ResetTemplate(r.Context(), code); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "恢复默认模板失败")
		return
	}
	writeOK(w, s.templateDetail(def, nil))
}

func (s *mailService) handleConsolePreviewTemplate(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	code := r.PathValue("code")
	var req struct {
		Subject *string `json:"subject"`
		HTML    *string `json:"html"`
		Layout  *string `json:"layout"`
	}
	if err := readJSONLimited(w, r, &req, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	layoutHTML, _, err := s.currentLayoutHTML(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共版式失败")
		return
	}
	if def.IsLayout {
		if req.HTML != nil {
			if err := validateSharedLayoutHTML(*req.HTML); err != nil {
				writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
				return
			}
			layoutHTML = *req.HTML
		}
		sampleDef, sampleTmpl, err := s.currentTemplate(r.Context(), templateCodeWorklogSubmit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "加载示例模板失败")
			return
		}
		rendered, err := renderByDefinition(sampleDef, layoutHTML, sampleTmpl.Subject, sampleTmpl.HTML, sampleDef.SampleValues, s.branding.current(r.Context()), s.cfg.siteBaseURL, renderTargetPreview)
		if err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		writeOK(w, rendered)
		return
	}

	_, stored, err := s.currentTemplate(r.Context(), code)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
		return
	}
	subject := stored.Subject
	body := stored.HTML
	if req.Subject != nil {
		subject = *req.Subject
	}
	if req.HTML != nil {
		body = *req.HTML
	}
	if req.Layout != nil && strings.TrimSpace(*req.Layout) != "" {
		if err := validateSharedLayoutHTML(*req.Layout); err != nil {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		layoutHTML = *req.Layout
	}
	rendered, err := renderByDefinition(def, layoutHTML, subject, body, def.SampleValues, s.branding.current(r.Context()), s.cfg.siteBaseURL, renderTargetPreview)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	writeOK(w, rendered)
}

func (s *mailService) handleConsoleTestTemplate(w http.ResponseWriter, r *http.Request, user sessionUser) {
	code := r.PathValue("code")
	if !s.dispatcher.configured(r.Context()) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "邮件服务未配置：请先在「发信服务商」添加可用 SMTP 邮箱")
		return
	}
	var req struct {
		To      string  `json:"to"`
		Subject *string `json:"subject"`
		HTML    *string `json:"html"`
		Layout  *string `json:"layout"`
	}
	if err := readJSONLimited(w, r, &req, 1<<20); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	target := strings.TrimSpace(req.To)
	if target == "" {
		target = strings.TrimSpace(user.Email)
	}
	if !isValidMailbox(target) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写有效的测试收件邮箱（或在 PhotolibIdp 为当前账号补全邮箱）")
		return
	}
	def, ok := lookupBuiltinTemplate(code)
	if !ok {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "模板不存在")
		return
	}
	layoutHTML, _, err := s.currentLayoutHTML(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取公共版式失败")
		return
	}
	var subject, body string
	renderDef := def
	if def.IsLayout {
		if req.HTML != nil {
			if err := validateSharedLayoutHTML(*req.HTML); err != nil {
				writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
				return
			}
			layoutHTML = *req.HTML
		}
		var tmpl storedTemplate
		renderDef, tmpl, err = s.currentTemplate(r.Context(), templateCodeWorklogSubmit)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "加载示例模板失败")
			return
		}
		subject, body = tmpl.Subject, tmpl.HTML
	} else {
		_, stored, err := s.currentTemplate(r.Context(), code)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取模板失败")
			return
		}
		subject, body = stored.Subject, stored.HTML
		if req.Subject != nil {
			subject = *req.Subject
		}
		if req.HTML != nil {
			body = *req.HTML
		}
		if req.Layout != nil && strings.TrimSpace(*req.Layout) != "" {
			if err := validateSharedLayoutHTML(*req.Layout); err != nil {
				writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
				return
			}
			layoutHTML = *req.Layout
		}
	}
	brand := s.branding.current(r.Context())
	rendered, err := renderByDefinition(renderDef, layoutHTML, subject, body, renderDef.SampleValues, brand, s.cfg.siteBaseURL, renderTargetEmail)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	res, err := s.dispatcher.send(r.Context(), outgoingMail{
		To:           target,
		ToName:       user.DisplayName,
		FromName:     brand.Title,
		Subject:      "[测试] " + rendered.Subject,
		HTML:         rendered.HTML,
		PlainText:    rendered.PlainText,
		InlineImages: rendered.InlineImages,
	})
	if err != nil {
		writeError(w, http.StatusConflict, "MAIL_DELIVERY_FAILED", err.Error())
		return
	}
	writeOK(w, map[string]string{
		"email":        target,
		"fromAddress":  res.FromAddress,
		"providerName": res.ProviderName,
	})
}

// =========================================================================
// Console: Dynamic Mail Providers (requires mail.admin)
// =========================================================================

type providerView struct {
	ID                int64      `json:"id"`
	Name              string     `json:"name"`
	Driver            string     `json:"driver"`
	Host              string     `json:"host"`
	Port              int        `json:"port"`
	Username          string     `json:"username"`
	FromAddress       string     `json:"fromAddress"`
	Sender            string     `json:"sender"`
	FromName          string     `json:"fromName"`
	ReplyTo           string     `json:"replyTo"`
	CCAddresses       []string   `json:"ccAddresses"`
	Security          string     `json:"security"`
	Enabled           bool       `json:"enabled"`
	SortOrder         int        `json:"sortOrder"`
	RateLimitPerMin   int        `json:"rateLimitPerMin"`
	PasswordEncrypted bool       `json:"passwordEncrypted"`
	LastSuccessAt     *time.Time `json:"lastSuccessAt,omitempty"`
	LastFailureAt     *time.Time `json:"lastFailureAt,omitempty"`
	LastError         string     `json:"lastError,omitempty"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

func toProviderView(p mailProviderRecord) providerView {
	cc := p.CCAddresses
	if cc == nil {
		cc = []string{}
	}
	return providerView{
		ID:                p.ID,
		Name:              p.Name,
		Driver:            p.Driver,
		Host:              p.Host,
		Port:              p.Port,
		Username:          p.Username,
		FromAddress:       p.FromAddress,
		Sender:            p.sender(),
		FromName:          p.FromName,
		ReplyTo:           p.ReplyTo,
		CCAddresses:       cc,
		Security:          p.Security,
		Enabled:           p.Enabled,
		SortOrder:         p.SortOrder,
		RateLimitPerMin:   p.RateLimitPerMin,
		PasswordEncrypted: isEncryptedSecret(p.PasswordSecret),
		LastSuccessAt:     p.LastSuccessAt,
		LastFailureAt:     p.LastFailureAt,
		LastError:         p.LastError,
		UpdatedAt:         p.UpdatedAt,
	}
}

func (s *mailService) handleListProviders(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	list, err := s.store.ListProviders(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取发信服务商列表失败")
		return
	}
	views := make([]providerView, 0, len(list))
	for _, p := range list {
		views = append(views, toProviderView(p))
	}
	var envView any
	if fb := s.cfg.envFallback; fb != nil {
		envView = map[string]any{
			"host":     fb.Host,
			"port":     fb.Port,
			"username": fb.Username,
			"sender":   fb.sender(),
			"security": fb.Security,
		}
	}
	writeOK(w, map[string]any{
		"providers":   views,
		"envFallback": envView,
		"encrypting":  s.cipher.encrypting(),
	})
}

type providerInput struct {
	Name            string   `json:"name"`
	Driver          string   `json:"driver"`
	Host            string   `json:"host"`
	Port            int      `json:"port"`
	Username        string   `json:"username"`
	Password        string   `json:"password"`
	FromAddress     string   `json:"fromAddress"`
	FromName        string   `json:"fromName"`
	ReplyTo         string   `json:"replyTo"`
	CCAddresses     []string `json:"ccAddresses"`
	Security        string   `json:"security"`
	Enabled         *bool    `json:"enabled"`
	RateLimitPerMin int      `json:"rateLimitPerMin"`
}

func normalizeProviderInput(in providerInput, creating bool) (mailProviderRecord, bool, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return mailProviderRecord{}, false, errors.New("请填写发信服务商名称")
	}
	if len([]rune(name)) > 100 {
		return mailProviderRecord{}, false, errors.New("发信服务商名称不能超过 100 个字")
	}
	driver := strings.ToUpper(strings.TrimSpace(in.Driver))
	if driver == "" {
		driver = driverSMTP
	}
	if driver != driverSMTP {
		return mailProviderRecord{}, false, errors.New("当前支持的驱动类型为 SMTP")
	}
	host := strings.TrimSpace(in.Host)
	if host == "" || len(host) > 255 || !hostPattern.MatchString(host) {
		return mailProviderRecord{}, false, errors.New("SMTP 服务器地址格式无效，例如 smtp.qq.com")
	}
	if in.Port < 1 || in.Port > 65535 {
		return mailProviderRecord{}, false, errors.New("端口必须在 1～65535 之间")
	}
	username := strings.TrimSpace(in.Username)
	if username == "" || len(username) > 255 || strings.ContainsAny(username, "\r\n") {
		return mailProviderRecord{}, false, errors.New("请填写有效的 SMTP 登录名")
	}
	password := in.Password
	hasPassword := strings.TrimSpace(password) != ""
	if creating && !hasPassword {
		return mailProviderRecord{}, false, errors.New("请填写密码或授权码")
	}
	if hasPassword && (len(password) > 512 || strings.ContainsAny(password, "\r\n")) {
		return mailProviderRecord{}, false, errors.New("密码格式不正确")
	}
	fromAddress := strings.TrimSpace(in.FromAddress)
	if fromAddress != "" && (len(fromAddress) > 255 || !isValidMailbox(fromAddress)) {
		return mailProviderRecord{}, false, errors.New("发件地址不是有效的邮箱地址")
	}
	if fromAddress == "" && !isValidMailbox(username) {
		return mailProviderRecord{}, false, errors.New("SMTP 登录名不是邮箱地址，请单独填写发件地址（例如 SendGrid / SES / 企业中继场景）")
	}
	fromName := strings.TrimSpace(lineBreakPattern.ReplaceAllString(in.FromName, " "))
	if len([]rune(fromName)) > 100 {
		return mailProviderRecord{}, false, errors.New("发件人显示名不能超过 100 个字")
	}
	replyTo := strings.TrimSpace(in.ReplyTo)
	if replyTo != "" && (len(replyTo) > 255 || !isValidMailbox(replyTo)) {
		return mailProviderRecord{}, false, errors.New("回信地址不是有效的邮箱地址")
	}
	cc, err := normalizeCCList(in.CCAddresses)
	if err != nil {
		return mailProviderRecord{}, false, err
	}
	security := strings.ToUpper(strings.TrimSpace(in.Security))
	if security != securitySSL && security != securitySTARTTLS && security != securityNone {
		return mailProviderRecord{}, false, errors.New("加密方式只能是 SSL、STARTTLS 或 NONE")
	}
	if in.RateLimitPerMin < 0 || in.RateLimitPerMin > 10000 {
		return mailProviderRecord{}, false, errors.New("每分钟发信上限必须在 0～10000 之间")
	}
	enabled := in.Enabled == nil || *in.Enabled
	return mailProviderRecord{
		Name:            name,
		Driver:          driver,
		Host:            host,
		Port:            in.Port,
		Username:        username,
		FromAddress:     fromAddress,
		FromName:        fromName,
		ReplyTo:         replyTo,
		CCAddresses:     cc,
		Security:        security,
		Enabled:         enabled,
		RateLimitPerMin: in.RateLimitPerMin,
	}, hasPassword, nil
}

func normalizeCCList(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool)
	for _, item := range raw {
		email := strings.TrimSpace(item)
		if email == "" {
			continue
		}
		if len(email) > 255 || !isValidMailbox(email) {
			return nil, errors.New("抄送地址格式不正确：" + clipString(email, 100))
		}
		key := strings.ToLower(email)
		if !seen[key] {
			seen[key] = true
			out = append(out, email)
			if len(out) > maxCCAddresses {
				return nil, fmt.Errorf("最多配置 %d 个抄送地址", maxCCAddresses)
			}
		}
	}
	return out, nil
}

func (s *mailService) handleCreateProvider(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	var in providerInput
	if err := readJSONLimited(w, r, &in, 128<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	rec, _, err := normalizeProviderInput(in, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	sealed, err := s.cipher.seal(in.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "加密发信密码失败")
		return
	}
	rec.PasswordSecret = sealed
	created, err := s.store.CreateProvider(r.Context(), rec)
	if errors.Is(err, errProviderLimit) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("最多配置 %d 个发信服务商", maxProviders))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "添加发信服务商失败")
		return
	}
	writeOK(w, toProviderView(created))
}

func (s *mailService) handleUpdateProvider(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	var in providerInput
	if err := readJSONLimited(w, r, &in, 128<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	rec, hasPassword, err := normalizeProviderInput(in, false)
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec.ID = id
	if hasPassword {
		sealed, err := s.cipher.seal(in.Password)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "加密发信密码失败")
			return
		}
		rec.PasswordSecret = sealed
	}
	updated, err := s.store.UpdateProvider(r.Context(), rec, hasPassword)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "修改发信服务商失败")
		return
	}
	writeOK(w, toProviderView(updated))
}

func (s *mailService) handleDeleteProvider(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	err = s.store.DeleteProvider(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除发信服务商失败")
		return
	}
	writeOK(w, nil)
}

func (s *mailService) handleReorderProviders(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	var req struct {
		IDs []int64 `json:"ids"`
	}
	if err := readJSONLimited(w, r, &req, 64<<10); err != nil || len(req.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请提供完整的发信服务商排序列表")
		return
	}
	list, err := s.store.ReorderProviders(r.Context(), req.IDs)
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "发信服务商列表已变化，请刷新后再调整顺序")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "调整顺序失败")
		return
	}
	views := make([]providerView, 0, len(list))
	for _, p := range list {
		views = append(views, toProviderView(p))
	}
	writeOK(w, views)
}

func (s *mailService) handleTestProvider(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	var req struct {
		To string `json:"to"`
	}
	_ = readJSONLimited(w, r, &req, 16<<10)
	target := strings.TrimSpace(req.To)
	if target == "" {
		target = strings.TrimSpace(user.Email)
	}
	if !isValidMailbox(target) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写有效的测试收件邮箱（或在 PhotolibIdp 补全当前账号邮箱）")
		return
	}
	brand := s.branding.current(r.Context())
	now := time.Now().Format("2006-01-02 15:04:05")
	subject := "[测试] PhotolibMail 发信服务商连通性测试"
	plain := fmt.Sprintf("这是一封由 %s 邮件服务发出的发信服务商连通性测试邮件。\n发送时间：%s", brand.Title, now)
	htmlBody := fmt.Sprintf(`<p>这是一封由 <strong>%s</strong> 统一邮件服务发出的发信服务商连通性测试邮件。</p><p style="color:#666;font-size:13px;">发送时间：%s</p>`, brand.Title, now)

	res, sendErr := s.dispatcher.sendVia(r.Context(), id, outgoingMail{
		To:        target,
		ToName:    user.DisplayName,
		FromName:  brand.Title,
		Subject:   subject,
		HTML:      htmlBody,
		PlainText: plain,
	})
	if errors.Is(sendErr, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "发信服务商不存在")
		return
	}
	if sendErr != nil {
		writeError(w, http.StatusConflict, "MAIL_DELIVERY_FAILED", sendErr.Error())
		return
	}
	writeOK(w, map[string]string{
		"email":        target,
		"fromAddress":  res.FromAddress,
		"providerName": res.ProviderName,
	})
}

// =========================================================================
// Console: API Clients Management (requires mail.admin)
// =========================================================================

func (s *mailService) handleListClients(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	list, err := s.store.ListClients(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取接入应用列表失败")
		return
	}
	writeOK(w, list)
}

func (s *mailService) handleCreateClient(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	var req struct {
		Name             string   `json:"name"`
		ClientCode       string   `json:"clientCode"`
		Description      string   `json:"description"`
		AllowedTemplates []string `json:"allowedTemplates"`
	}
	if err := readJSONLimited(w, r, &req, 64<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	name := strings.TrimSpace(req.Name)
	code := strings.ToLower(strings.TrimSpace(req.ClientCode))
	if name == "" || len([]rune(name)) > 100 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写应用名称（不超过 100 个字）")
		return
	}
	if !clientCodePattern.MatchString(code) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "应用标识须为 2～64 位小写字母、数字或 ._-，例如 photolib 或 deplyt")
		return
	}
	rawToken := "pm_" + randomToken()
	created, err := s.store.CreateClient(r.Context(), apiClientRecord{
		Name:             name,
		ClientCode:       code,
		Description:      clipString(req.Description, 250),
		TokenHash:        sha256Hex(rawToken),
		TokenPrefix:      rawToken[:12],
		AllowedTemplates: cleanStringList(req.AllowedTemplates),
		Enabled:          true,
	})
	if errors.Is(err, errDuplicateKey) {
		writeError(w, http.StatusConflict, "DUPLICATE_RESOURCE", "应用标识已存在："+code)
		return
	}
	if errors.Is(err, errClientLimit) {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("最多创建 %d 个接入应用", maxClients))
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建接入应用失败")
		return
	}
	writeOK(w, map[string]any{
		"client": created,
		"token":  rawToken,
	})
}

func (s *mailService) handleUpdateClient(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	var req struct {
		Name             string   `json:"name"`
		Description      string   `json:"description"`
		AllowedTemplates []string `json:"allowedTemplates"`
		Enabled          bool     `json:"enabled"`
	}
	if err := readJSONLimited(w, r, &req, 64<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > 100 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请填写应用名称")
		return
	}
	updated, err := s.store.UpdateClient(r.Context(), apiClientRecord{
		ID:               id,
		Name:             name,
		Description:      clipString(req.Description, 250),
		AllowedTemplates: cleanStringList(req.AllowedTemplates),
		Enabled:          req.Enabled,
	})
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存接入应用失败")
		return
	}
	writeOK(w, updated)
}

func (s *mailService) handleRotateClientToken(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	rawToken := "pm_" + randomToken()
	updated, err := s.store.RotateClientToken(r.Context(), id, sha256Hex(rawToken), rawToken[:12])
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "重置应用令牌失败")
		return
	}
	writeOK(w, map[string]any{
		"client": updated,
		"token":  rawToken,
	})
}

func (s *mailService) handleDeleteClient(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	err = s.store.DeleteClient(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "接入应用不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除接入应用失败")
		return
	}
	writeOK(w, nil)
}

// =========================================================================
// Console: Delivery Logs & Retry
// =========================================================================

func (s *mailService) handleListMessages(w http.ResponseWriter, r *http.Request, user sessionUser) {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	pageSize, _ := strconv.Atoi(q.Get("pageSize"))
	filter := messageFilter{
		Status:    strings.ToUpper(strings.TrimSpace(q.Get("status"))),
		SourceApp: strings.TrimSpace(q.Get("sourceApp")),
		Keyword:   strings.TrimSpace(q.Get("keyword")),
		Page:      page,
		PageSize:  pageSize,
	}
	if !user.hasPermission(permAdmin) {
		filter.SenderUserID = user.ID
	} else if q.Get("mine") == "true" {
		filter.SenderUserID = user.ID
	}
	res, err := s.store.ListMessages(r.Context(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询发信记录失败")
		return
	}
	// Omit full HTML body in list views to keep payloads fast & compact
	for i := range res.Items {
		res.Items[i].HTMLBody = ""
		res.Items[i].PlainText = ""
	}
	writeOK(w, res)
}

func (s *mailService) handleRetryMessage(w http.ResponseWriter, r *http.Request, user sessionUser) {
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
	if !user.hasPermission(permAdmin) && msg.SenderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权重发此邮件")
		return
	}
	if strings.TrimSpace(msg.HTMLBody) == "" && strings.TrimSpace(msg.PlainText) == "" {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "该邮件未保存正文快照，请从源业务系统发起重发")
		return
	}
	updated, err := s.store.RequeueMessage(r.Context(), id)
	if errors.Is(err, errConflict) {
		writeError(w, http.StatusConflict, "RESOURCE_STATE_CONFLICT", "仅失败状态的邮件支持重发")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "重新入队失败")
		return
	}
	if updated.BatchID != nil {
		_, _ = s.store.RefreshBatchProgress(r.Context(), *updated.BatchID)
	}
	s.worker.wake()
	writeOK(w, updated)
}

func cleanStringList(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool)
	for _, s := range raw {
		t := strings.TrimSpace(s)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

func readJSONLimited(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) error {
	body := http.MaxBytesReader(w, r.Body, maxBytes)
	defer body.Close()
	return json.NewDecoder(body).Decode(dst)
}

// =========================================================================
// Console: OSS Attachments & Admin Link TTL Settings
// =========================================================================

type attachmentSettingView struct {
	OSSEnabled       bool       `json:"ossEnabled"`
	CDNEnabled       bool       `json:"cdnEnabled"`
	CDNDomain        string     `json:"cdnDomain,omitempty"`
	TTLMinutes       int        `json:"ttlMinutes"`
	TTLLabel         string     `json:"ttlLabel"`
	MinTTLMinutes    int        `json:"minTtlMinutes"`
	MaxTTLMinutes    int        `json:"maxTtlMinutes"`
	MaxFileMB        int        `json:"maxFileMb"`
	MinFileMB        int        `json:"minFileMb"`
	MaxAllowedFileMB int        `json:"maxAllowedFileMb"`
	UpdatedByName    string     `json:"updatedByName,omitempty"`
	UpdatedAt        *time.Time `json:"updatedAt,omitempty"`
}

type attachmentItemView struct {
	attachmentRecord
	TTLLabel  string `json:"ttlLabel"`
	SizeLabel string `json:"sizeLabel"`
	Expired   bool   `json:"expired"`
	IsImage   bool   `json:"isImage"`
}

func toAttachmentItemView(rec attachmentRecord, now time.Time) attachmentItemView {
	return attachmentItemView{
		attachmentRecord: rec,
		TTLLabel:         formatAttachmentTTL(rec.TTLMinutes),
		SizeLabel:        formatFileSize(rec.SizeBytes),
		Expired:          !rec.ExpiresAt.IsZero() && !now.Before(rec.ExpiresAt),
		IsImage:          isSafeInlineImageType(rec.ContentType),
	}
}

func isSafeInlineImageType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	switch ct {
	case "image/jpeg", "image/jpg", "image/png", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func (s *mailService) effectiveAttachmentSetting(ctx context.Context) (attachmentSettingView, error) {
	maxTTL := s.storage.MaxTTLMinutes()
	ttlMinutes := defaultAttachmentTTLMinutes
	maxFileMB := s.cfg.oss.DefaultMaxFileMB
	if maxFileMB < minAttachmentMB || maxFileMB > maxAttachmentMB {
		maxFileMB = defaultMaxAttachmentMB
	}
	var updatedByName string
	var updatedAt *time.Time
	rec, found, err := s.store.GetAttachmentSetting(ctx)
	if err != nil {
		return attachmentSettingView{}, err
	}
	if found {
		if rec.TTLMinutes >= minAttachmentTTLMinutes {
			ttlMinutes = rec.TTLMinutes
		}
		if rec.MaxFileMB >= minAttachmentMB && rec.MaxFileMB <= maxAttachmentMB {
			maxFileMB = rec.MaxFileMB
		}
		updatedByName = rec.UpdatedByName
		updatedAt = rec.UpdatedAt
	}
	if ttlMinutes > maxTTL {
		ttlMinutes = maxTTL
	}
	return attachmentSettingView{
		OSSEnabled:       s.storage.Enabled(),
		CDNEnabled:       s.storage.CDNEnabled(),
		CDNDomain:        s.storage.CDNDomain(),
		TTLMinutes:       ttlMinutes,
		TTLLabel:         formatAttachmentTTL(ttlMinutes),
		MinTTLMinutes:    minAttachmentTTLMinutes,
		MaxTTLMinutes:    maxTTL,
		MaxFileMB:        maxFileMB,
		MinFileMB:        minAttachmentMB,
		MaxAllowedFileMB: maxAttachmentMB,
		UpdatedByName:    updatedByName,
		UpdatedAt:        updatedAt,
	}, nil
}

func (s *mailService) handleGetAttachmentSetting(w http.ResponseWriter, r *http.Request, _ sessionUser) {
	view, err := s.effectiveAttachmentSetting(r.Context())
	if err != nil {
		s.logger.Error("读取附件有效期配置失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取附件设置失败")
		return
	}
	writeOK(w, view)
}

func (s *mailService) handleUpdateAttachmentSetting(w http.ResponseWriter, r *http.Request, user sessionUser) {
	var req struct {
		TTLMinutes int `json:"ttlMinutes"`
		MaxFileMB  int `json:"maxFileMb"`
	}
	if err := readJSONLimited(w, r, &req, 64<<10); err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求内容无法解析")
		return
	}
	current, err := s.effectiveAttachmentSetting(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取当前附件设置失败")
		return
	}
	maxTTL := s.storage.MaxTTLMinutes()
	if req.TTLMinutes < minAttachmentTTLMinutes || req.TTLMinutes > maxTTL {
		if s.storage.CDNEnabled() {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("链接有效期必须在 %d 分钟～%s（%d 分钟）之间", minAttachmentTTLMinutes, formatAttachmentTTL(maxTTL), maxTTL))
		} else {
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("链接有效期必须在 %d 分钟～%s（%d 分钟）之间（OSS 预签名上限 7 天，如需最长 30 天请启用阿里云 CDN 鉴权）", minAttachmentTTLMinutes, formatAttachmentTTL(maxTTL), maxTTL))
		}
		return
	}
	maxMB := req.MaxFileMB
	if maxMB == 0 {
		maxMB = current.MaxFileMB
	}
	if maxMB < minAttachmentMB || maxMB > maxAttachmentMB {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("单文件上传上限必须在 %d～%d MB 之间", minAttachmentMB, maxAttachmentMB))
		return
	}
	if _, err := s.store.SaveAttachmentSetting(r.Context(), req.TTLMinutes, maxMB, user.ID, user.DisplayName); err != nil {
		s.logger.Error("保存附件有效期设置失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存附件设置失败")
		return
	}
	view, err := s.effectiveAttachmentSetting(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取更新后的附件设置失败")
		return
	}
	writeOK(w, view)
}

func (s *mailService) handleUploadAttachment(w http.ResponseWriter, r *http.Request, user sessionUser) {
	if !s.storage.Enabled() {
		writeError(w, http.StatusConflict, "OSS_NOT_CONFIGURED", "尚未配置阿里云 OSS，暂不支持上传文件。请管理员在服务端 .env 中配置 OSS_BUCKET 与 OSS_REGION 等参数")
		return
	}
	setting, err := s.effectiveAttachmentSetting(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取附件设置失败")
		return
	}
	maxBytes := int64(setting.MaxFileMB) << 20
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(2<<20))

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请使用 multipart/form-data 上传文件（字段名 file）")
		return
	}

	var (
		foundFile  bool
		origName   string
		headerType string
		sizeBytes  int64
		shaHex     string
		tmpFile    *os.File
	)
	defer func() {
		if tmpFile != nil {
			name := tmpFile.Name()
			_ = tmpFile.Close()
			_ = os.Remove(name)
		}
	}()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", fmt.Sprintf("文件大小超过管理员设置的上限（最大 %d MB）", setting.MaxFileMB))
				return
			}
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "读取上传内容失败")
			return
		}
		if part.FormName() != "file" {
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64<<10))
			_ = part.Close()
			continue
		}
		foundFile = true
		origName = sanitizeFileName(part.FileName())
		headerType = strings.TrimSpace(part.Header.Get("Content-Type"))

		tmpFile, err = os.CreateTemp("", "pmail-oss-upload-*")
		if err != nil {
			_ = part.Close()
			writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建临时上传文件失败")
			return
		}
		hasher := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(part, maxBytes+1))
		_ = part.Close()
		if copyErr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(copyErr, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", fmt.Sprintf("文件大小超过管理员设置的上限（最大 %d MB）", setting.MaxFileMB))
				return
			}
			writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "读取上传文件流失败")
			return
		}
		if n > maxBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "FILE_TOO_LARGE", fmt.Sprintf("文件大小超过管理员设置的上限（最大 %d MB）", setting.MaxFileMB))
			return
		}
		sizeBytes = n
		shaHex = hex.EncodeToString(hasher.Sum(nil))
		break
	}

	if !foundFile || tmpFile == nil {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "请选择要上传的文件（字段名 file）")
		return
	}
	if sizeBytes == 0 {
		writeError(w, http.StatusBadRequest, "VALIDATION_ERROR", "不能上传空文件")
		return
	}

	contentType := detectUploadContentType(tmpFile, headerType, origName)
	if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "准备上传文件流失败")
		return
	}

	now := time.Now().UTC()
	key := fmt.Sprintf("%s%04d/%02d/%s/%s", s.storage.Prefix(), now.Year(), int(now.Month()), randomToken()[:16], origName)
	if err := s.storage.PutPrivate(r.Context(), key, tmpFile, sizeBytes, contentType); err != nil {
		s.logger.Error("上传文件到 OSS 失败", "key", key, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_UPLOAD_FAILED", "上传文件到阿里云 OSS 失败："+err.Error())
		return
	}

	ttl := time.Duration(setting.TTLMinutes) * time.Minute
	downloadURL, expiresAt, err := s.storage.SignDownload(r.Context(), key, origName, ttl)
	if err != nil {
		_ = s.storage.Delete(context.Background(), key)
		s.logger.Error("签发 OSS 下载链接失败", "key", key, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_SIGN_FAILED", "签发限时下载链接失败："+err.Error())
		return
	}

	created, err := s.store.CreateAttachment(r.Context(), attachmentRecord{
		ObjectKey:        key,
		FileName:         origName,
		ContentType:      contentType,
		SizeBytes:        sizeBytes,
		SHA256:           shaHex,
		UploaderUserID:   user.ID,
		UploaderUserName: user.DisplayName,
		TTLMinutes:       setting.TTLMinutes,
		ExpiresAt:        expiresAt,
	})
	if err != nil {
		_ = s.storage.Delete(context.Background(), key)
		s.logger.Error("保存附件记录失败", "key", key, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存附件记录失败")
		return
	}

	writeOK(w, map[string]any{
		"attachment":  toAttachmentItemView(created, time.Now()),
		"downloadUrl": downloadURL,
		"ttlMinutes":  setting.TTLMinutes,
		"ttlLabel":    setting.TTLLabel,
		"expiresAt":   expiresAt,
		"cdnEnabled":  setting.CDNEnabled,
	})
}

func detectUploadContentType(f *os.File, headerType, fileName string) string {
	var detected string
	var head [512]byte
	if _, err := f.Seek(0, io.SeekStart); err == nil {
		n, _ := f.Read(head[:])
		if n > 0 {
			if mt, _, err := mime.ParseMediaType(http.DetectContentType(head[:n])); err == nil {
				detected = strings.ToLower(strings.TrimSpace(mt))
			}
		}
	}
	if isSafeInlineImageType(detected) {
		return detected
	}
	if ext := strings.ToLower(filepath.Ext(fileName)); ext != "" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			if mt, _, err := mime.ParseMediaType(byExt); err == nil && mt != "" {
				mt = strings.ToLower(strings.TrimSpace(mt))
				// Never trust extension alone to classify non-image bytes as an inline raster image.
				if !isSafeInlineImageType(mt) {
					return mt
				}
			}
		}
	}
	if mt, _, err := mime.ParseMediaType(headerType); err == nil && mt != "" && mt != "application/octet-stream" {
		mt = strings.ToLower(strings.TrimSpace(mt))
		if !isSafeInlineImageType(mt) {
			return mt
		}
	}
	if detected != "" {
		return detected
	}
	return "application/octet-stream"
}

func (s *mailService) handleListAttachments(w http.ResponseWriter, r *http.Request, user sessionUser) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	ownerFilter := ""
	if !user.hasPermission(permAdmin) || r.URL.Query().Get("mine") == "true" {
		ownerFilter = user.ID
	}
	list, err := s.store.ListAttachments(r.Context(), ownerFilter, limit)
	if err != nil {
		s.logger.Error("查询附件列表失败", "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询附件列表失败")
		return
	}
	now := time.Now()
	views := make([]attachmentItemView, 0, len(list))
	for _, rec := range list {
		views = append(views, toAttachmentItemView(rec, now))
	}
	writeOK(w, views)
}

func (s *mailService) handleSignAttachment(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "附件记录不存在")
		return
	}
	att, err := s.store.GetAttachment(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "附件记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询附件记录失败")
		return
	}
	if !user.hasPermission(permAdmin) && att.UploaderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权为他人上传的附件签发链接")
		return
	}
	if !s.storage.Enabled() {
		writeError(w, http.StatusConflict, "OSS_NOT_CONFIGURED", "尚未配置阿里云 OSS，无法签发下载链接")
		return
	}
	setting, err := s.effectiveAttachmentSetting(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "读取附件有效期设置失败")
		return
	}
	ttl := time.Duration(setting.TTLMinutes) * time.Minute
	downloadURL, expiresAt, err := s.storage.SignDownload(r.Context(), att.ObjectKey, att.FileName, ttl)
	if err != nil {
		s.logger.Error("重新签发 OSS 下载链接失败", "id", id, "error", err)
		writeError(w, http.StatusBadGateway, "OSS_SIGN_FAILED", "签发限时下载链接失败："+err.Error())
		return
	}
	updated, err := s.store.UpdateAttachmentExpiry(r.Context(), att.ID, setting.TTLMinutes, expiresAt)
	if err != nil {
		updated = att
		updated.TTLMinutes = setting.TTLMinutes
		updated.ExpiresAt = expiresAt
	}
	writeOK(w, map[string]any{
		"attachment":  toAttachmentItemView(updated, time.Now()),
		"downloadUrl": downloadURL,
		"ttlMinutes":  setting.TTLMinutes,
		"ttlLabel":    setting.TTLLabel,
		"expiresAt":   expiresAt,
		"cdnEnabled":  setting.CDNEnabled,
	})
}

func (s *mailService) handleDeleteAttachment(w http.ResponseWriter, r *http.Request, user sessionUser) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "附件记录不存在")
		return
	}
	att, err := s.store.GetAttachment(r.Context(), id)
	if errors.Is(err, errNotFound) {
		writeError(w, http.StatusNotFound, "RESOURCE_NOT_FOUND", "附件记录不存在")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询附件记录失败")
		return
	}
	if !user.hasPermission(permAdmin) && att.UploaderUserID != user.ID {
		writeError(w, http.StatusForbidden, "FORBIDDEN", "无权删除他人上传的附件")
		return
	}
	if s.storage.Enabled() {
		if err := s.storage.Delete(r.Context(), att.ObjectKey); err != nil {
			s.logger.Error("删除 OSS 附件对象失败", "id", id, "key", att.ObjectKey, "error", err)
			writeError(w, http.StatusBadGateway, "OSS_DELETE_FAILED", "删除 OSS 文件失败："+err.Error())
			return
		}
	}
	if err := s.store.DeleteAttachment(r.Context(), att.ID); err != nil && !errors.Is(err, errNotFound) {
		writeError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除附件记录失败")
		return
	}
	writeOK(w, nil)
}

// resolveComposeAttachments signs download links for the given attachments.
// For a scheduled send (sendAt in the future) the link lifetime is extended by
// the scheduling delay so recipients still get the full configured TTL.
func (s *mailService) resolveComposeAttachments(ctx context.Context, user sessionUser, rawIDs []int64, forSend bool, sendAt time.Time) ([]signedAttachmentLink, int, string, string) {
	uniqueIDs := make([]int64, 0, len(rawIDs))
	seen := make(map[int64]bool, len(rawIDs))
	for _, id := range rawIDs {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return nil, 0, "", ""
	}
	if len(uniqueIDs) > maxAttachmentsPerCompose {
		return nil, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("单封邮件最多附带 %d 个 OSS 附件", maxAttachmentsPerCompose)
	}
	records, err := s.store.GetAttachmentsByIDs(ctx, uniqueIDs)
	if err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "读取附件记录失败"
	}
	byID := make(map[int64]attachmentRecord, len(records))
	for _, rec := range records {
		byID[rec.ID] = rec
	}
	setting, err := s.effectiveAttachmentSetting(ctx)
	if err != nil {
		return nil, http.StatusInternalServerError, "INTERNAL_ERROR", "读取附件有效期设置失败"
	}
	ttl := time.Duration(setting.TTLMinutes) * time.Minute
	signTTL := ttl
	if delay := time.Until(sendAt); forSend && delay > 0 {
		signTTL = ttl + delay
		if maxTTL := time.Duration(s.storage.MaxTTLMinutes()) * time.Minute; s.storage.Enabled() && signTTL > maxTTL {
			latest := time.Now().Add(maxTTL - ttl)
			return nil, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf(
				"附件下载链接需在发送后保持 %s 有效，而存储服务签名最长 %s，因此带附件的定时发送最晚只能设在 %s（北京时间）之前；请提前发送时间，或请管理员缩短附件有效期",
				formatAttachmentTTL(setting.TTLMinutes), formatAttachmentTTL(s.storage.MaxTTLMinutes()), formatScheduleTime(latest))
		}
	}
	links := make([]signedAttachmentLink, 0, len(uniqueIDs))
	for _, id := range uniqueIDs {
		rec, ok := byID[id]
		if !ok {
			return nil, http.StatusNotFound, "RESOURCE_NOT_FOUND", fmt.Sprintf("附件 #%d 不存在或已被删除", id)
		}
		if !user.hasPermission(permAdmin) && rec.UploaderUserID != user.ID {
			return nil, http.StatusForbidden, "FORBIDDEN", "无权附加他人上传的文件"
		}
		var downloadURL string
		var expiresAt time.Time
		if s.storage.Enabled() {
			downloadURL, expiresAt, err = s.storage.SignDownload(ctx, rec.ObjectKey, rec.FileName, signTTL)
			if err != nil {
				s.logger.Error("签发邮件附件链接失败", "id", rec.ID, "error", err)
				return nil, http.StatusBadGateway, "OSS_SIGN_FAILED", "签发附件下载链接失败：" + err.Error()
			}
			if forSend {
				_, _ = s.store.UpdateAttachmentExpiry(ctx, rec.ID, setting.TTLMinutes, expiresAt)
			}
		} else if forSend {
			return nil, http.StatusConflict, "OSS_NOT_CONFIGURED", "尚未配置阿里云 OSS，无法签发附件下载链接"
		} else {
			downloadURL = "#attachment-preview"
			expiresAt = time.Now().Add(ttl)
		}
		links = append(links, signedAttachmentLink{
			ID:          rec.ID,
			FileName:    rec.FileName,
			SizeBytes:   rec.SizeBytes,
			ContentType: rec.ContentType,
			URL:         downloadURL,
			TTLMinutes:  setting.TTLMinutes,
			ExpiresAt:   expiresAt,
		})
	}
	return links, 0, "", ""
}
