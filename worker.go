package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"
)

type mailWorker struct {
	cfg        config
	store      mailStore
	dispatcher *mailDispatcher
	logger     *slog.Logger

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup
}

func newMailWorker(cfg config, store mailStore, dispatcher *mailDispatcher, logger *slog.Logger) *mailWorker {
	return &mailWorker{
		cfg:        cfg,
		store:      store,
		dispatcher: dispatcher,
		logger:     logger,
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
}

func (w *mailWorker) start(ctx context.Context) {
	if n, err := w.store.RecoverInterruptedMessages(ctx, "服务重启时邮件正在发送中，无法确认是否送达，请按需手动重发"); err != nil {
		w.logger.Warn("恢复异常中断邮件失败", "error", err)
	} else if n > 0 {
		w.logger.Warn("已将重启中断的发送中邮件标记为失败", "count", n)
	}
	w.wg.Add(1)
	go w.loop()
}

func (w *mailWorker) wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *mailWorker) stop() {
	close(w.stopCh)
	w.wg.Wait()
}

func (w *mailWorker) loop() {
	defer w.wg.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	sem := make(chan struct{}, max(1, w.cfg.concurrency))
	var inflight sync.WaitGroup

	for {
		w.dispatchAvailable(sem, &inflight)
		select {
		case <-w.stopCh:
			inflight.Wait()
			return
		case <-w.wakeCh:
		case <-ticker.C:
		}
	}
}

func (w *mailWorker) dispatchAvailable(sem chan struct{}, inflight *sync.WaitGroup) {
	for {
		select {
		case <-w.stopCh:
			return
		default:
		}
		free := cap(sem) - len(sem)
		if free <= 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		items, err := w.store.ClaimPendingMessages(ctx, time.Now(), free)
		cancel()
		if err != nil {
			w.logger.Warn("认领待发邮件失败", "error", err)
			return
		}
		if len(items) == 0 {
			return
		}
		for _, item := range items {
			sem <- struct{}{}
			inflight.Add(1)
			go func(msg mailMessageRecord) {
				defer func() {
					if w.cfg.sendInterval > 0 {
						select {
						case <-time.After(w.cfg.sendInterval):
						case <-w.stopCh:
						}
					}
					<-sem
					inflight.Done()
					w.wake()
				}()
				w.processOne(msg)
			}(item)
		}
	}
}

func (w *mailWorker) processOne(msg mailMessageRecord) {
	ctx, cancel := context.WithTimeout(context.Background(), w.cfg.connectTimeout+w.cfg.readTimeout+30*time.Second)
	defer cancel()

	images, err := decodeInlineImages(msg.InlineImagesJSON)
	if err != nil {
		w.logger.Warn("解析队列内嵌图片失败", "messageId", msg.ID, "error", err)
	}
	res, sendErr := w.dispatcher.send(ctx, outgoingMail{
		To:           msg.RecipientEmail,
		ToName:       msg.RecipientName,
		FromName:     msg.FromName,
		Subject:      msg.Subject,
		HTML:         msg.HTMLBody,
		PlainText:    msg.PlainText,
		InlineImages: images,
	})
	if sendErr == nil {
		if err := w.store.MarkMessageSent(ctx, msg.ID, res, time.Now(), false); err != nil {
			w.logger.Warn("更新邮件发送成功状态失败", "messageId", msg.ID, "error", err)
		}
	} else {
		var retryAt *time.Time
		var derr *deliveryError
		canRetry := true
		if errors.As(sendErr, &derr) && !derr.FallbackAllowed {
			canRetry = false
		}
		if canRetry && msg.Attempts < msg.MaxAttempts {
			delay := retryBackoff(msg.Attempts)
			t := time.Now().Add(delay)
			retryAt = &t
		}
		if err := w.store.MarkMessageFailedOrRetry(ctx, msg.ID, sendErr.Error(), retryAt); err != nil {
			w.logger.Warn("更新邮件失败状态出错", "messageId", msg.ID, "error", err)
		}
	}
	if msg.BatchID != nil {
		if _, err := w.store.RefreshBatchProgress(ctx, *msg.BatchID); err != nil {
			w.logger.Warn("刷新群发批次进度失败", "batchId", *msg.BatchID, "error", err)
		}
	}
}

func retryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return 15 * time.Second
	case 2:
		return time.Minute
	default:
		return 3 * time.Minute
	}
}

func encodeInlineImages(images []inlineImage) (string, error) {
	if len(images) == 0 {
		return "", nil
	}
	serialized := make([]inlineImage, 0, len(images))
	for _, img := range images {
		if len(img.Data) == 0 && img.DataBase64 == "" {
			continue
		}
		b64 := img.DataBase64
		if b64 == "" {
			b64 = base64.StdEncoding.EncodeToString(img.Data)
		}
		serialized = append(serialized, inlineImage{
			ContentID:   img.ContentID,
			ContentType: img.ContentType,
			DataBase64:  b64,
		})
	}
	if len(serialized) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(serialized)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeInlineImages(raw string) ([]inlineImage, error) {
	if raw == "" {
		return nil, nil
	}
	var list []inlineImage
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := make([]inlineImage, 0, len(list))
	for _, item := range list {
		if item.DataBase64 == "" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(item.DataBase64)
		if err != nil {
			return nil, err
		}
		item.Data = data
		out = append(out, item)
	}
	return out, nil
}
