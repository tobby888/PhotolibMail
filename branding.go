package main

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const maxBrandIconBytes = 6 << 20

//go:embed web/brand/*.png
var brandFiles embed.FS

type brandSnapshot struct {
	Title       string
	Slogan      string
	Icon        []byte
	ContentType string
}

func (b brandSnapshot) dataURI() string {
	ct := b.ContentType
	if ct == "" {
		ct = "image/png"
	}
	return "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(b.Icon)
}

type brandCache struct {
	origin string
	client *http.Client
	mu     sync.Mutex
	until  time.Time
	snap   brandSnapshot
}

func newBrandCache(origin string) *brandCache {
	return &brandCache{
		origin: strings.TrimRight(origin, "/"),
		client: &http.Client{Timeout: 6 * time.Second, CheckRedirect: rejectRedirect},
		snap:   defaultBrandSnapshot("camera"),
	}
}

func defaultBrandSnapshot(iconName string) brandSnapshot {
	body, ct := builtinBrandImage(iconName)
	return brandSnapshot{
		Title:       "PhotoLib",
		Slogan:      "校园摄影图片工作站",
		Icon:        body,
		ContentType: ct,
	}
}

func (b *brandCache) current(ctx context.Context) brandSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	if time.Now().Before(b.until) {
		return b.snap
	}
	if b.origin != "" {
		if snap, next, err := b.fetch(ctx); err == nil {
			b.snap = snap
			b.until = time.Now().Add(60 * time.Second)
			if now := time.Now(); next.After(now) && next.Before(b.until) {
				b.until = next
			}
			return b.snap
		}
	}
	if len(b.snap.Icon) == 0 {
		b.snap = defaultBrandSnapshot("camera")
	}
	b.until = time.Now().Add(15 * time.Second)
	return b.snap
}

func (b *brandCache) serveIcon(w http.ResponseWriter, r *http.Request) {
	snap := b.current(r.Context())
	w.Header().Set("Content-Type", snap.ContentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(snap.Icon)
}

func (b *brandCache) fetch(ctx context.Context) (brandSnapshot, time.Time, error) {
	var settings struct {
		Code string `json:"code"`
		Data struct {
			SiteName          string    `json:"siteName"`
			Title             string    `json:"title"`
			Slogan            string    `json:"slogan"`
			SiteSlogan        string    `json:"siteSlogan"`
			IconType          string    `json:"iconType"`
			BuiltinIcon       string    `json:"builtinIcon"`
			CustomIconURL     string    `json:"customIconUrl"`
			DisplayIconType   string    `json:"displayIconType"`
			DisplayIconURL    string    `json:"displayIconUrl"`
			NextIconRefreshAt time.Time `json:"nextIconRefreshAt"`
		} `json:"data"`
	}
	body, _, err := b.read(ctx, "/api/v1/branding", 64<<10)
	if err != nil {
		return brandSnapshot{}, time.Time{}, err
	}
	if err := json.Unmarshal(body, &settings); err != nil || settings.Code != "OK" {
		return brandSnapshot{}, time.Time{}, errors.New("invalid PhotoLib branding")
	}
	d := settings.Data
	title := strings.TrimSpace(d.Title)
	if title == "" {
		title = strings.TrimSpace(d.SiteName)
	}
	if title == "" {
		title = "PhotoLib"
	}
	slogan := strings.TrimSpace(d.Slogan)
	if slogan == "" {
		slogan = strings.TrimSpace(d.SiteSlogan)
	}
	iconType, iconURL := d.DisplayIconType, d.DisplayIconURL
	if iconType == "" {
		iconType, iconURL = d.IconType, d.CustomIconURL
	}
	if iconType != "custom" {
		img, ct := builtinBrandImage(d.BuiltinIcon)
		return brandSnapshot{Title: title, Slogan: slogan, Icon: img, ContentType: ct}, d.NextIconRefreshAt, nil
	}
	icon, err := url.Parse(iconURL)
	if err != nil || icon.IsAbs() || icon.Host != "" || icon.User != nil || icon.Fragment != "" ||
		(icon.Path != "/api/v1/branding/icon" &&
			!(strings.HasPrefix(icon.Path, "/api/v1/branding/scheduled-icons/") &&
				strings.HasSuffix(icon.Path, "/icon") &&
				strings.Count(icon.Path, "/") == 6)) {
		return brandSnapshot{}, time.Time{}, errors.New("invalid PhotoLib brand icon URL")
	}
	imgBody, ct, err := b.read(ctx, icon.RequestURI(), maxBrandIconBytes)
	if err != nil {
		return brandSnapshot{}, time.Time{}, err
	}
	if !strings.HasPrefix(ct, "image/") {
		return brandSnapshot{}, time.Time{}, errors.New("invalid PhotoLib brand icon content type")
	}
	return brandSnapshot{Title: title, Slogan: slogan, Icon: imgBody, ContentType: ct}, d.NextIconRefreshAt, nil
}

func (b *brandCache) read(ctx context.Context, path string, limit int64) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.origin+path, nil)
	if err != nil {
		return nil, "", err
	}
	res, err := b.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", errors.New("PhotoLib branding unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > limit {
		return nil, "", errors.New("PhotoLib branding payload too large")
	}
	return data, strings.Split(res.Header.Get("Content-Type"), ";")[0], nil
}

func builtinBrandImage(name string) ([]byte, string) {
	file := "web/brand/camera.png"
	switch name {
	case "aperture", "bulb", "camera", "picture", "star":
		file = "web/brand/" + name + ".png"
	}
	body, err := brandFiles.ReadFile(file)
	if err != nil {
		panic(err)
	}
	return body, "image/png"
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}
