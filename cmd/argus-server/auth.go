package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "argus_session"
	stateCookie   = "argus_oauth"
	sessionTTL    = 7 * 24 * time.Hour
)

type session struct {
	Login   string
	CSRF    string
	Expires time.Time
	IP      string
}

type oauthState struct {
	Bind    bool // created by the setup flow: the GitHub user that completes it becomes admin
	Expires time.Time
}

type Auth struct {
	app       *App
	mu        sync.Mutex
	sessions  map[string]*session // key: sha256(token)
	states    map[string]oauthState
	setupCode string // empty once an admin is bound
	httpc     *http.Client
}

func newAuth(app *App) *Auth {
	a := &Auth{app: app, sessions: map[string]*session{}, states: map[string]oauthState{},
		httpc: &http.Client{Timeout: 15 * time.Second}}
	a.initSetupCode()
	go func() {
		for range time.Tick(10 * time.Minute) {
			a.mu.Lock()
			now := time.Now()
			for k, s := range a.sessions {
				if now.After(s.Expires) {
					delete(a.sessions, k)
				}
			}
			for k, s := range a.states {
				if now.After(s.Expires) {
					delete(a.states, k)
				}
			}
			a.mu.Unlock()
		}
	}()
	return a
}

func (a *Auth) setupPath() string { return filepath.Join(a.app.dataDir, "setup-code") }

// initSetupCode creates the one-time setup code (only readable by the service user / root).
func (a *Auth) initSetupCode() {
	bound := false
	a.app.store.View(func(d *Data) { bound = d.Settings.AdminGitHubID != 0 })
	if bound {
		_ = os.Remove(a.setupPath())
		return
	}
	if b, err := os.ReadFile(a.setupPath()); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		a.setupCode = strings.TrimSpace(string(b))
	} else {
		a.setupCode = randHex(12)
		_ = os.WriteFile(a.setupPath(), []byte(a.setupCode+"\n"), 0o600)
	}
	log.Printf("SETUP MODE: no admin bound yet. One-time setup code is in %s (or run: argus-server setup-code)", a.setupPath())
}

func (a *Auth) inSetup() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.setupCode != ""
}

func (a *Auth) current(r *http.Request) (*session, string) {
	c, err := r.Cookie(sessionCookie)
	if err != nil || len(c.Value) != 64 {
		return nil, ""
	}
	key := sha256Hex(c.Value)
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.sessions[key]
	if s == nil || time.Now().After(s.Expires) {
		return nil, ""
	}
	return s, key
}

// requireAdmin protects admin endpoints: valid session + CSRF header + same-origin for writes.
func (a *Auth) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s, _ := a.current(r)
		if s == nil {
			writeErr(w, http.StatusUnauthorized, "login required")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !eqConst(r.Header.Get("X-Argus-CSRF"), s.CSRF) || !a.sameOrigin(r) {
				writeErr(w, http.StatusForbidden, "csrf check failed")
				return
			}
		}
		h(w, r)
	}
}

func (a *Auth) sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true // non-browser or same-origin GET-like navigation; CSRF token still required
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

func (a *Auth) newSession(w http.ResponseWriter, r *http.Request, login string) {
	tok := randHex(32)
	a.mu.Lock()
	a.sessions[sha256Hex(tok)] = &session{Login: login, CSRF: randHex(16), Expires: time.Now().Add(sessionTTL), IP: clientIP(r)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteStrictMode, MaxAge: int(sessionTTL.Seconds())})
}

func (a *Auth) handleMe(w http.ResponseWriter, r *http.Request) {
	s, _ := a.current(r)
	var title string
	a.app.store.View(func(d *Data) { title = d.Settings.Title })
	if s == nil {
		writeJSON(w, 200, map[string]any{"admin": false, "setup": a.inSetup(), "title": title})
		return
	}
	writeJSON(w, 200, map[string]any{"admin": true, "login": s.Login, "csrf": s.CSRF, "setup": false, "title": title})
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if _, key := a.current(r); key != "" {
		a.mu.Lock()
		delete(a.sessions, key)
		a.mu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleSetup: POST {code, client_id, client_secret, public_url} -> {redirect}
func (a *Auth) handleSetup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code         string `json:"code"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if !readJSON(w, r, 4<<10, &req) {
		return
	}
	a.mu.Lock()
	code := a.setupCode
	a.mu.Unlock()
	if code == "" {
		writeErr(w, http.StatusConflict, "already set up")
		return
	}
	if !eqConst(strings.TrimSpace(req.Code), code) {
		a.app.store.Audit(clientIP(r), "-", "setup.bad_code", "")
		writeErr(w, http.StatusForbidden, "wrong setup code")
		return
	}
	req.ClientID, req.ClientSecret = strings.TrimSpace(req.ClientID), strings.TrimSpace(req.ClientSecret)
	if len(req.ClientID) < 10 || len(req.ClientID) > 64 || len(req.ClientSecret) < 20 || len(req.ClientSecret) > 128 {
		writeErr(w, http.StatusBadRequest, "invalid GitHub OAuth credentials")
		return
	}
	_ = a.app.store.Update(func(d *Data) error {
		d.Settings.GitHubClientID, d.Settings.GitHubClientSecret = req.ClientID, req.ClientSecret
		return nil
	})
	writeJSON(w, 200, map[string]string{"redirect": a.startOAuth(w, true)})
}

func (a *Auth) startOAuth(w http.ResponseWriter, bind bool) string {
	st := randHex(16)
	a.mu.Lock()
	a.states[st] = oauthState{Bind: bind, Expires: time.Now().Add(10 * time.Minute)}
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: st, Path: "/auth/", HttpOnly: true, Secure: true,
		SameSite: http.SameSiteLaxMode, MaxAge: 600})
	var cid, pub string
	a.app.store.View(func(d *Data) { cid, pub = d.Settings.GitHubClientID, d.Settings.PublicURL })
	q := url.Values{"client_id": {cid}, "state": {st}, "scope": {""}, "allow_signup": {"false"},
		"redirect_uri": {pub + "/auth/github/callback"}}
	return "https://github.com/login/oauth/authorize?" + q.Encode()
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if a.inSetup() {
		http.Redirect(w, r, "/#/setup", http.StatusFound)
		return
	}
	http.Redirect(w, r, a.startOAuth(w, false), http.StatusFound)
}

func (a *Auth) handleCallback(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	st := r.URL.Query().Get("state")
	ck, err := r.Cookie(stateCookie)
	http.SetCookie(w, &http.Cookie{Name: stateCookie, Value: "", Path: "/auth/", MaxAge: -1, HttpOnly: true, Secure: true})
	if err != nil || len(st) != 32 || !eqConst(ck.Value, st) {
		http.Error(w, "invalid OAuth state", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	ost, ok := a.states[st]
	delete(a.states, st) // single use
	a.mu.Unlock()
	if !ok || time.Now().After(ost.Expires) {
		http.Error(w, "OAuth state expired, please retry", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" || len(code) > 128 {
		http.Error(w, "missing code", http.StatusBadRequest)
		return
	}
	uid, login, err := a.githubUser(r.Context(), code)
	if err != nil {
		log.Printf("github oauth: %v", err)
		http.Error(w, "GitHub login failed", http.StatusBadGateway)
		return
	}
	var adminID int64
	a.app.store.View(func(d *Data) { adminID = d.Settings.AdminGitHubID })

	switch {
	case adminID == 0 && ost.Bind && a.inSetup():
		_ = a.app.store.Update(func(d *Data) error {
			if d.Settings.AdminGitHubID != 0 {
				return errors.New("race")
			}
			d.Settings.AdminGitHubID, d.Settings.AdminLogin = uid, login
			return nil
		})
		a.mu.Lock()
		a.setupCode = ""
		a.mu.Unlock()
		_ = os.Remove(a.setupPath())
		a.app.store.Audit(ip, login, "setup.bound_admin", fmt.Sprintf("github id %d", uid))
		log.Printf("admin bound to GitHub user %s (%d)", login, uid)
	case adminID != 0 && uid == adminID:
		if login != "" {
			_ = a.app.store.Update(func(d *Data) error { d.Settings.AdminLogin = login; return nil })
		}
	default:
		a.app.store.Audit(ip, login, "login.denied", fmt.Sprintf("github id %d", uid))
		a.app.alerts.notify("login-denied:"+login, fmt.Sprintf("⚠️ 拒绝登录：GitHub 用户 <b>%s</b> 尝试登录管理后台（IP %s）", esc(login), esc(ip)), time.Hour)
		http.Error(w, "this GitHub account is not the administrator", http.StatusForbidden)
		return
	}
	a.newSession(w, r, login)
	a.app.store.Audit(ip, login, "login.ok", "")
	var notify bool
	a.app.store.View(func(d *Data) { notify = d.Alerts.NotifyLogin })
	if notify {
		a.app.alerts.notify("", fmt.Sprintf("🔐 管理员 <b>%s</b> 登录了后台（IP %s）", esc(login), esc(ip)), 0)
	}
	http.Redirect(w, r, "/#/admin", http.StatusFound)
}

func (a *Auth) githubUser(ctx context.Context, code string) (int64, string, error) {
	var cid, sec string
	a.app.store.View(func(d *Data) { cid, sec = d.Settings.GitHubClientID, d.Settings.GitHubClientSecret })
	form := url.Values{"client_id": {cid}, "client_secret": {sec}, "code": {code}}
	req, _ := http.NewRequestWithContext(ctx, "POST", "https://github.com/login/oauth/access_token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := a.httpc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&tok); err != nil || tok.AccessToken == "" {
		return 0, "", fmt.Errorf("token exchange failed: %v %s", err, tok.Error)
	}
	req, _ = http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp2, err := a.httpc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp2.Body.Close()
	var u struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	if err := json.NewDecoder(io.LimitReader(resp2.Body, 256<<10)).Decode(&u); err != nil || u.ID == 0 {
		return 0, "", fmt.Errorf("user lookup failed: %v", err)
	}
	return u.ID, u.Login, nil
}
