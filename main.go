package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(logger); err != nil {
		logger.Error("photolib-mail stopped", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := loadConfig(".env")
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := openMySQLStore(ctx, cfg.dbDSN)
	if err != nil {
		return err
	}
	defer store.Close()

	storage, err := newObjectStorage(cfg.oss)
	if err != nil {
		return err
	}
	if storage.Enabled() {
		logger.Info("已启用阿里云 OSS 附件存储", "bucket", cfg.oss.Bucket, "region", cfg.oss.Region, "cdn", storage.CDNEnabled(), "maxTtlMinutes", storage.MaxTTLMinutes())
	} else {
		logger.Info("未配置阿里云 OSS，邮件附件上传功能处于关闭状态")
	}

	svc := newMailService(cfg, store, storage, logger)
	svc.worker.start(ctx)
	defer svc.worker.stop()

	handler, err := newServerHandler(svc, true)
	if err != nil {
		return err
	}

	server := &http.Server{
		Addr:              cfg.listenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("photolib-mail listening", "address", cfg.listenAddr, "origin", cfg.publicOrigin)
		serverErr <- server.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		return err
	case <-ctx.Done():
		stop()
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return err
		}
		if err := <-serverErr; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func newMailService(cfg config, store mailStore, storage objectStorage, logger *slog.Logger) *mailService {
	if storage == nil {
		storage = disabledObjectStorage{}
	}
	cipher := newSecretCipher(cfg.encryptionKey)
	if !cipher.encrypting() {
		logger.Warn("未配置 MAIL_ENCRYPTION_KEY，发信服务商密码将以明文前缀保存，生产环境请务必设置密钥")
	}
	branding := newBrandCache(cfg.photoLibOrigin)
	dispatcher := newMailDispatcher(cfg, store, cipher, logger)
	worker := newMailWorker(cfg, store, dispatcher, logger)
	auth := newIDPAuthenticator(cfg)
	return &mailService{
		cfg:        cfg,
		store:      store,
		storage:    storage,
		cipher:     cipher,
		branding:   branding,
		dispatcher: dispatcher,
		worker:     worker,
		auth:       auth,
		logger:     logger,
	}
}

func newServerHandler(svc *mailService, mountUI bool) (http.Handler, error) {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := svc.store.Ping(ctx); err != nil {
			writeError(w, http.StatusServiceUnavailable, "DB_UNAVAILABLE", "MySQL 连接异常")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	// Branding proxy
	mux.HandleFunc("GET /api/v1/branding/icon", svc.branding.serveIcon)

	// PhotolibIdp SSO routes
	mux.HandleFunc("GET /auth/login", svc.auth.handleLoginStart)
	mux.HandleFunc("GET /auth/callback", svc.auth.handleCallback)
	mux.HandleFunc("GET /api/v1/auth/session", svc.handleConsoleSession)
	mux.HandleFunc("POST /api/v1/auth/logout", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != svc.cfg.publicOrigin {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "请求来源无效")
			return
		}
		svc.auth.handleLogout(w, r)
	})

	// Unified Machine-to-Machine Mail API (for PhotoLib, Deplyt, PhotolibIdp, etc.)
	mux.HandleFunc("GET /api/v1/send/status", svc.requireAppClient(svc.handleAppSendStatus))
	mux.HandleFunc("POST /api/v1/send", svc.requireAppClient(svc.handleAppSend))
	mux.HandleFunc("GET /api/v1/send/{id}", svc.requireAppClient(svc.handleAppGetMessage))
	mux.HandleFunc("POST /api/v1/send/{id}/cancel", svc.requireAppClient(svc.handleAppCancelMessage))
	mux.HandleFunc("GET /api/v1/templates/{code}", svc.requireAppClient(svc.handleAppGetTemplate))
	mux.HandleFunc("POST /api/v1/templates/{code}/render", svc.requireAppClient(svc.handleAppRenderTemplate))

	// Console: Custom Message Composer (requires mail.compose or admin)
	mux.HandleFunc("GET /api/v1/directory/users", svc.auth.requirePermission(permCompose, svc.handleDirectoryUsers))
	mux.HandleFunc("POST /api/v1/compose/preview", svc.auth.requirePermission(permCompose, svc.handleComposePreview))
	mux.HandleFunc("POST /api/v1/compose/send", svc.auth.requirePermission(permCompose, svc.handleComposeSend))
	mux.HandleFunc("GET /api/v1/compose/batches", svc.auth.requirePermission(permCompose, svc.handleListBatches))
	mux.HandleFunc("GET /api/v1/compose/batches/{id}", svc.auth.requirePermission(permCompose, svc.handleGetBatch))
	mux.HandleFunc("POST /api/v1/compose/batches/{id}/retry", svc.auth.requirePermission(permCompose, svc.handleRetryBatch))
	mux.HandleFunc("POST /api/v1/compose/batches/{id}/cancel", svc.auth.requirePermission(permCompose, svc.handleCancelBatch))

	// Console: Recipient spreadsheet import & personal address book (requires mail.compose)
	mux.HandleFunc("POST /api/v1/recipients/import", svc.auth.requirePermission(permCompose, svc.handleImportRecipients))
	mux.HandleFunc("GET /api/v1/contacts", svc.auth.requirePermission(permCompose, svc.handleListContacts))
	mux.HandleFunc("POST /api/v1/contacts", svc.auth.requirePermission(permCompose, svc.handleCreateContact))
	mux.HandleFunc("POST /api/v1/contacts/batch", svc.auth.requirePermission(permCompose, svc.handleBatchUpsertContacts))
	mux.HandleFunc("PUT /api/v1/contacts/{id}", svc.auth.requirePermission(permCompose, svc.handleUpdateContact))
	mux.HandleFunc("DELETE /api/v1/contacts/{id}", svc.auth.requirePermission(permCompose, svc.handleDeleteContact))

	// Console: Compose drafts (content stored in private OSS, owner-only)
	mux.HandleFunc("GET /api/v1/drafts", svc.auth.requirePermission(permCompose, svc.handleListDrafts))
	mux.HandleFunc("POST /api/v1/drafts", svc.auth.requirePermission(permCompose, svc.handleCreateDraft))
	mux.HandleFunc("GET /api/v1/drafts/{id}", svc.auth.requirePermission(permCompose, svc.handleGetDraft))
	mux.HandleFunc("PUT /api/v1/drafts/{id}", svc.auth.requirePermission(permCompose, svc.handleUpdateDraft))
	mux.HandleFunc("DELETE /api/v1/drafts/{id}", svc.auth.requirePermission(permCompose, svc.handleDeleteDraft))

	// Console: OSS Attachments & Admin Link TTL Settings
	mux.HandleFunc("GET /api/v1/settings/attachments", svc.auth.requirePermission(permCompose, svc.handleGetAttachmentSetting))
	mux.HandleFunc("PUT /api/v1/settings/attachments", svc.auth.requirePermission(permAdmin, svc.handleUpdateAttachmentSetting))
	mux.HandleFunc("POST /api/v1/attachments", svc.auth.requirePermission(permCompose, svc.handleUploadAttachment))
	mux.HandleFunc("GET /api/v1/attachments", svc.auth.requirePermission(permCompose, svc.handleListAttachments))
	mux.HandleFunc("POST /api/v1/attachments/{id}/sign", svc.auth.requirePermission(permCompose, svc.handleSignAttachment))
	mux.HandleFunc("DELETE /api/v1/attachments/{id}", svc.auth.requirePermission(permCompose, svc.handleDeleteAttachment))

	// Console: Templates Center (requires mail.templates or admin)
	mux.HandleFunc("GET /api/v1/console/templates", svc.auth.requirePermission(permTemplates, svc.handleConsoleListTemplates))
	mux.HandleFunc("GET /api/v1/console/templates/{code}", svc.auth.requirePermission(permTemplates, svc.handleConsoleGetTemplate))
	mux.HandleFunc("PUT /api/v1/console/templates/{code}", svc.auth.requirePermission(permTemplates, svc.handleConsoleSaveTemplate))
	mux.HandleFunc("DELETE /api/v1/console/templates/{code}", svc.auth.requirePermission(permTemplates, svc.handleConsoleResetTemplate))
	mux.HandleFunc("POST /api/v1/console/templates/{code}/preview", svc.auth.requirePermission(permTemplates, svc.handleConsolePreviewTemplate))
	mux.HandleFunc("POST /api/v1/console/templates/{code}/test", svc.auth.requirePermission(permTemplates, svc.handleConsoleTestTemplate))

	// Console: Dynamic Multi-Provider SMTP Management (requires mail.admin)
	mux.HandleFunc("GET /api/v1/providers", svc.auth.requirePermission(permAdmin, svc.handleListProviders))
	mux.HandleFunc("POST /api/v1/providers", svc.auth.requirePermission(permAdmin, svc.handleCreateProvider))
	mux.HandleFunc("PUT /api/v1/providers/order", svc.auth.requirePermission(permAdmin, svc.handleReorderProviders))
	mux.HandleFunc("PUT /api/v1/providers/{id}", svc.auth.requirePermission(permAdmin, svc.handleUpdateProvider))
	mux.HandleFunc("DELETE /api/v1/providers/{id}", svc.auth.requirePermission(permAdmin, svc.handleDeleteProvider))
	mux.HandleFunc("POST /api/v1/providers/{id}/test", svc.auth.requirePermission(permAdmin, svc.handleTestProvider))

	// Console: API Client Token Management (requires mail.admin)
	mux.HandleFunc("GET /api/v1/clients", svc.auth.requirePermission(permAdmin, svc.handleListClients))
	mux.HandleFunc("POST /api/v1/clients", svc.auth.requirePermission(permAdmin, svc.handleCreateClient))
	mux.HandleFunc("PUT /api/v1/clients/{id}", svc.auth.requirePermission(permAdmin, svc.handleUpdateClient))
	mux.HandleFunc("POST /api/v1/clients/{id}/rotate", svc.auth.requirePermission(permAdmin, svc.handleRotateClientToken))
	mux.HandleFunc("DELETE /api/v1/clients/{id}", svc.auth.requirePermission(permAdmin, svc.handleDeleteClient))

	// Console: Delivery Logs (admin sees all; mail.compose sees own messages)
	mux.HandleFunc("GET /api/v1/messages", svc.auth.requirePermission(permCompose, svc.handleListMessages))
	mux.HandleFunc("POST /api/v1/messages/{id}/retry", svc.auth.requirePermission(permCompose, svc.handleRetryMessage))
	mux.HandleFunc("POST /api/v1/messages/{id}/cancel", svc.auth.requirePermission(permCompose, svc.handleCancelMessage))

	if mountUI {
		if err := registerUI(mux); err != nil {
			return nil, err
		}
	}
	return securityHeaders(mux), nil
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob: https:; style-src 'self' 'unsafe-inline'; frame-src 'self' blob: data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeOK(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, map[string]any{
		"code":    "OK",
		"message": "success",
		"data":    data,
	})
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"code":    code,
		"message": message,
		"details": []any{},
	})
}
