package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	loginCookieName   = "__Host-photolib-mail-login"
	sessionCookieName = "__Host-photolib-mail-session"
	sessionDuration   = 8 * time.Hour
	idpRefreshEvery   = 2 * time.Minute

	permCompose   = "mail.compose"
	permTemplates = "mail.templates"
	permAdmin     = "mail.admin"
)

type sessionUser struct {
	ID          string   `json:"id"`
	Username    string   `json:"username"`
	DisplayName string   `json:"displayName"`
	Email       string   `json:"email,omitempty"`
	Admin       bool     `json:"admin"`
	Permissions []string `json:"permissions"`
}

func (u sessionUser) hasPermission(code string) bool {
	if u.Admin || slices.Contains(u.Permissions, permAdmin) {
		return true
	}
	return slices.Contains(u.Permissions, code)
}

func (u sessionUser) canAccessConsole() bool {
	return u.Admin ||
		slices.Contains(u.Permissions, permAdmin) ||
		slices.Contains(u.Permissions, permTemplates) ||
		slices.Contains(u.Permissions, permCompose)
}

type authSession struct {
	user           sessionUser
	accessToken    string
	refreshToken   string
	lastVerifiedAt time.Time
	expiresAt      time.Time
}

type directoryUser struct {
	ID          string   `json:"id"`
	Username    string   `json:"username"`
	DisplayName string   `json:"displayName"`
	Email       string   `json:"email,omitempty"`
	Admin       bool     `json:"admin"`
	Enabled     bool     `json:"enabled"`
	Permissions []string `json:"permissions,omitempty"`
}

type idpAuthenticator struct {
	publicOrigin string
	idpOrigin    string
	clientID     string
	clientSecret string
	httpClient   *http.Client

	mu       sync.Mutex
	sessions map[string]authSession

	dirMu       sync.Mutex
	dirUsers    []directoryUser
	dirCachedAt time.Time
}

func newIDPAuthenticator(cfg config) *idpAuthenticator {
	return &idpAuthenticator{
		publicOrigin: cfg.publicOrigin,
		idpOrigin:    cfg.idpOrigin,
		clientID:     cfg.idpClientID,
		clientSecret: cfg.idpSecret,
		httpClient:   &http.Client{Timeout: 10 * time.Second, CheckRedirect: rejectRedirect},
		sessions:     make(map[string]authSession),
	}
}

func randomToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func validToken(token string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(token)
	return err == nil && len(b) == 32 && len(token) == 43
}

func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func setSecureCookie(w http.ResponseWriter, origin, name, value string, maxAge int) {
	cookieName := name
	secure := strings.HasPrefix(origin, "https://")
	if !secure {
		cookieName = strings.TrimPrefix(name, "__Host-")
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		Secure:   secure,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   maxAge,
	})
}

func readSecureCookie(r *http.Request, origin, name string) (*http.Cookie, error) {
	if !strings.HasPrefix(origin, "https://") {
		return r.Cookie(strings.TrimPrefix(name, "__Host-"))
	}
	return r.Cookie(name)
}

func (a *idpAuthenticator) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	state, verifier := randomToken(), randomToken()
	challenge := pkceChallenge(verifier)
	q := url.Values{
		"client_id":             {a.clientID},
		"redirect_uri":          {a.publicOrigin + "/auth/callback"},
		"response_type":         {"code"},
		"state":                 {state},
		"challenge":             {challenge},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	setSecureCookie(w, a.publicOrigin, loginCookieName, state+"."+verifier, 600)
	http.Redirect(w, r, a.idpOrigin+"/oauth/authorize?"+q.Encode(), http.StatusSeeOther)
}

func (a *idpAuthenticator) handleCallback(w http.ResponseWriter, r *http.Request) {
	cookie, err := readSecureCookie(r, a.publicOrigin, loginCookieName)
	code, state := r.URL.Query().Get("code"), r.URL.Query().Get("state")
	if err != nil || !validToken(code) || !validToken(state) {
		http.Redirect(w, r, "/#login?error=failed", http.StatusSeeOther)
		return
	}
	expectedState, verifier, ok := strings.Cut(cookie.Value, ".")
	if !ok || subtle.ConstantTimeCompare([]byte(expectedState), []byte(state)) != 1 || !validToken(verifier) {
		http.Redirect(w, r, "/#login?error=failed", http.StatusSeeOther)
		return
	}
	setSecureCookie(w, a.publicOrigin, loginCookieName, "", -1)

	sess, err := a.exchangeCode(r.Context(), code, verifier)
	if err != nil {
		http.Redirect(w, r, "/#login?error=failed", http.StatusSeeOther)
		return
	}
	if !sess.user.canAccessConsole() {
		http.Redirect(w, r, "/#login?error=forbidden", http.StatusSeeOther)
		return
	}
	sid := randomToken()
	a.mu.Lock()
	a.pruneLocked(time.Now())
	a.sessions[sid] = sess
	a.mu.Unlock()
	setSecureCookie(w, a.publicOrigin, sessionCookieName, sid, int(sessionDuration.Seconds()))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (a *idpAuthenticator) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := readSecureCookie(r, a.publicOrigin, sessionCookieName); err == nil {
		a.mu.Lock()
		sess, exists := a.sessions[cookie.Value]
		delete(a.sessions, cookie.Value)
		a.mu.Unlock()
		if exists && sess.refreshToken != "" {
			go a.revokeRemoteToken(sess.refreshToken)
		}
	}
	setSecureCookie(w, a.publicOrigin, sessionCookieName, "", -1)
	writeOK(w, nil)
}

func (a *idpAuthenticator) exchangeCode(ctx context.Context, code, verifier string) (authSession, error) {
	payload, _ := json.Marshal(map[string]string{
		"clientId":     a.clientID,
		"clientSecret": a.clientSecret,
		"code":         code,
		"verifier":     verifier,
		"redirectUri":  a.publicOrigin + "/auth/callback",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.idpOrigin+"/api/v1/oauth/token", bytes.NewReader(payload))
	if err != nil {
		return authSession{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Idp-Client-Id", a.clientID)
	req.Header.Set("X-Idp-Client-Secret", a.clientSecret)

	res, err := a.httpClient.Do(req)
	if err != nil {
		return authSession{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return authSession{}, errors.New("token exchange rejected by PhotolibIdp")
	}
	var body struct {
		Code string `json:"code"`
		Data struct {
			ID           string   `json:"id"`
			Username     string   `json:"username"`
			DisplayName  string   `json:"displayName"`
			Email        string   `json:"email"`
			Admin        bool     `json:"admin"`
			Permissions  []string `json:"permissions"`
			AccessToken  string   `json:"accessToken"`
			RefreshToken string   `json:"refreshToken"`
		} `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.Code != "OK" || body.Data.ID == "" {
		return authSession{}, errors.New("invalid PhotolibIdp token response")
	}
	now := time.Now()
	perms := slices.Clone(body.Data.Permissions)
	if body.Data.Admin {
		perms = ensureAllAdminPerms(perms)
	}
	return authSession{
		user: sessionUser{
			ID:          body.Data.ID,
			Username:    body.Data.Username,
			DisplayName: body.Data.DisplayName,
			Email:       body.Data.Email,
			Admin:       body.Data.Admin,
			Permissions: perms,
		},
		accessToken:    body.Data.AccessToken,
		refreshToken:   body.Data.RefreshToken,
		lastVerifiedAt: now,
		expiresAt:      now.Add(sessionDuration),
	}, nil
}

func (a *idpAuthenticator) refreshFromIDP(ctx context.Context, sess authSession) (authSession, bool) {
	if sess.accessToken != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.idpOrigin+"/api/v1/oauth/userinfo", nil)
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+sess.accessToken)
			if res, err := a.httpClient.Do(req); err == nil {
				defer res.Body.Close()
				if res.StatusCode == http.StatusOK {
					var body struct {
						Code string `json:"code"`
						Data struct {
							ID          string   `json:"id"`
							Username    string   `json:"username"`
							DisplayName string   `json:"displayName"`
							Email       string   `json:"email"`
							Admin       bool     `json:"admin"`
							Permissions []string `json:"permissions"`
						} `json:"data"`
					}
					if json.NewDecoder(res.Body).Decode(&body) == nil && body.Code == "OK" && body.Data.ID != "" {
						perms := slices.Clone(body.Data.Permissions)
						if body.Data.Admin {
							perms = ensureAllAdminPerms(perms)
						}
						sess.user = sessionUser{
							ID:          body.Data.ID,
							Username:    body.Data.Username,
							DisplayName: body.Data.DisplayName,
							Email:       body.Data.Email,
							Admin:       body.Data.Admin,
							Permissions: perms,
						}
						sess.lastVerifiedAt = time.Now()
						return sess, sess.user.canAccessConsole()
					}
				}
			}
		}
	}
	if sess.refreshToken != "" {
		payload, _ := json.Marshal(map[string]string{
			"clientId":     a.clientID,
			"clientSecret": a.clientSecret,
			"refreshToken": sess.refreshToken,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.idpOrigin+"/api/v1/oauth/token/refresh", bytes.NewReader(payload))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			if res, err := a.httpClient.Do(req); err == nil {
				defer res.Body.Close()
				if res.StatusCode == http.StatusOK {
					var body struct {
						Code string `json:"code"`
						Data struct {
							AccessToken  string   `json:"accessToken"`
							RefreshToken string   `json:"refreshToken"`
							Permissions  []string `json:"permissions"`
							User         struct {
								ID          string   `json:"id"`
								Username    string   `json:"username"`
								DisplayName string   `json:"displayName"`
								Email       string   `json:"email"`
								Admin       bool     `json:"admin"`
								Permissions []string `json:"permissions"`
							} `json:"user"`
						} `json:"data"`
					}
					if json.NewDecoder(res.Body).Decode(&body) == nil && body.Code == "OK" && body.Data.User.ID != "" {
						perms := body.Data.Permissions
						if len(perms) == 0 {
							perms = body.Data.User.Permissions
						}
						if body.Data.User.Admin {
							perms = ensureAllAdminPerms(perms)
						}
						sess.user = sessionUser{
							ID:          body.Data.User.ID,
							Username:    body.Data.User.Username,
							DisplayName: body.Data.User.DisplayName,
							Email:       body.Data.User.Email,
							Admin:       body.Data.User.Admin,
							Permissions: slices.Clone(perms),
						}
						sess.accessToken = body.Data.AccessToken
						sess.refreshToken = body.Data.RefreshToken
						sess.lastVerifiedAt = time.Now()
						return sess, sess.user.canAccessConsole()
					}
				}
			}
		}
	}
	return sess, false
}

func (a *idpAuthenticator) revokeRemoteToken(refreshToken string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]string{"refreshToken": refreshToken})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.idpOrigin+"/api/v1/oauth/token/revoke", bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if res, err := a.httpClient.Do(req); err == nil {
		_ = res.Body.Close()
	}
}

func (a *idpAuthenticator) currentUser(r *http.Request) (sessionUser, bool) {
	cookie, err := readSecureCookie(r, a.publicOrigin, sessionCookieName)
	if err != nil || !validToken(cookie.Value) {
		return sessionUser{}, false
	}
	now := time.Now()
	a.mu.Lock()
	sess, ok := a.sessions[cookie.Value]
	if !ok || !now.Before(sess.expiresAt) {
		delete(a.sessions, cookie.Value)
		a.mu.Unlock()
		return sessionUser{}, false
	}
	needRefresh := now.Sub(sess.lastVerifiedAt) >= idpRefreshEvery && (sess.accessToken != "" || sess.refreshToken != "")
	a.mu.Unlock()

	if needRefresh {
		updated, valid := a.refreshFromIDP(r.Context(), sess)
		a.mu.Lock()
		if !valid {
			delete(a.sessions, cookie.Value)
			a.mu.Unlock()
			return sessionUser{}, false
		}
		a.sessions[cookie.Value] = updated
		a.mu.Unlock()
		return updated.user, true
	}
	return sess.user, true
}

func (a *idpAuthenticator) requirePermission(perm string, next func(http.ResponseWriter, *http.Request, sessionUser)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("Origin") != a.publicOrigin {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "请求来源无效")
			return
		}
		user, ok := a.currentUser(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "UNAUTHORIZED", "未登录或会话已过期，请通过 PhotolibIdp 重新登录")
			return
		}
		if perm != "" && !user.hasPermission(perm) {
			writeError(w, http.StatusForbidden, "FORBIDDEN", "你的账号在 PhotolibIdp 中未被授予此操作权限（需要权限："+perm+"）")
			return
		}
		next(w, r, user)
	}
}

func (a *idpAuthenticator) listDirectoryUsers(ctx context.Context) ([]directoryUser, error) {
	a.dirMu.Lock()
	if len(a.dirUsers) > 0 && time.Since(a.dirCachedAt) < 60*time.Second {
		cp := slices.Clone(a.dirUsers)
		a.dirMu.Unlock()
		return cp, nil
	}
	a.dirMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.idpOrigin+"/api/v1/oauth/users?clientId="+url.QueryEscape(a.clientID), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Idp-Client-Id", a.clientID)
	req.Header.Set("X-Idp-Client-Secret", a.clientSecret)

	res, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("无法从 PhotolibIdp 同步成员通讯录")
	}
	var body struct {
		Code string          `json:"code"`
		Data []directoryUser `json:"data"`
	}
	if err := json.NewDecoder(res.Body).Decode(&body); err != nil || body.Code != "OK" {
		return nil, errors.New("PhotolibIdp 成员通讯录响应格式无效")
	}
	a.dirMu.Lock()
	a.dirUsers = slices.Clone(body.Data)
	a.dirCachedAt = time.Now()
	a.dirMu.Unlock()
	return body.Data, nil
}

func (a *idpAuthenticator) pruneLocked(now time.Time) {
	for sid, sess := range a.sessions {
		if !now.Before(sess.expiresAt) {
			delete(a.sessions, sid)
		}
	}
}

func ensureAllAdminPerms(perms []string) []string {
	out := slices.Clone(perms)
	for _, code := range []string{permCompose, permTemplates, permAdmin} {
		if !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out
}
