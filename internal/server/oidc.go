package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/trappiz/blocky-dashboard/internal/config"
)

const (
	sessionCookie = "bd_session"
	loginCookie   = "bd_oidc"
	loginTTL      = 10 * time.Minute
)

// user is who a session belongs to.
type user struct {
	Subject string `json:"sub"`
	Name    string `json:"name,omitempty"`
	Email   string `json:"email,omitempty"`
}

type session struct {
	User    user  `json:"u"`
	Expires int64 `json:"exp"`
}

// loginState travels in a short-lived encrypted cookie from /auth/login to
// /auth/callback.
type loginState struct {
	State    string `json:"s"`
	Nonce    string `json:"n"`
	Verifier string `json:"v"` // PKCE code verifier
	Next     string `json:"r"`
	Expires  int64  `json:"exp"`
}

// oidcAuth signs browser users in with an OpenID Connect provider (Authorization
// Code flow with PKCE) and keeps them signed in with an encrypted cookie.
type oidcAuth struct {
	cfg    config.OIDCConfig
	base   string // ui.basePath without the trailing slash
	codec  *codec
	secure bool // Secure cookies: the redirect URL is https
	ttl    time.Duration
	http   *http.Client
	now    func() time.Time
	web    fs.FS // style.css and theme.js for the sign-in pages, served without auth

	mu       sync.Mutex
	provider *oidc.Provider // fetched on first use, so a provider outage doesn't stop startup
}

func newOIDC(cfg config.OIDCConfig, basePath string) (*oidcAuth, error) {
	secret := cfg.SessionSecret
	if secret == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		secret = string(b)
		log.Printf("auth.oidc: no sessionSecret set; using a random one, so sessions end when the dashboard restarts and are not shared between replicas")
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	} else if !contains(cfg.Scopes, oidc.ScopeOpenID) {
		cfg.Scopes = append([]string{oidc.ScopeOpenID}, cfg.Scopes...)
	}
	if cfg.GroupsClaim == "" {
		cfg.GroupsClaim = "groups"
	}
	hours := cfg.SessionHours
	if hours == 0 {
		hours = 12
	}
	c, err := newCodec(secret)
	if err != nil {
		return nil, err
	}
	return &oidcAuth{
		cfg:    cfg,
		base:   strings.TrimRight(basePath, "/"),
		codec:  c,
		secure: strings.HasPrefix(cfg.RedirectURL, "https://"),
		ttl:    time.Duration(hours) * time.Hour,
		http:   &http.Client{Timeout: 10 * time.Second},
		now:    time.Now,
	}, nil
}

func (o *oidcAuth) loginPath() string  { return o.base + "/auth/login" }
func (o *oidcAuth) logoutPath() string { return o.base + "/auth/logout" }
func (o *oidcAuth) home() string       { return o.base + "/" }

// endpoints returns the provider, its token verifier and the OAuth2 client,
// fetching the provider's discovery document on first use.
func (o *oidcAuth) endpoints(ctx context.Context) (*oidc.IDTokenVerifier, *oauth2.Config, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider == nil {
		ctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, o.http), 15*time.Second)
		defer cancel()
		p, err := oidc.NewProvider(ctx, o.cfg.Issuer)
		if err != nil {
			return nil, nil, fmt.Errorf("discovering %s: %w", o.cfg.Issuer, err)
		}
		o.provider = p
	}
	oc := &oauth2.Config{
		ClientID:     o.cfg.ClientID,
		ClientSecret: o.cfg.ClientSecret,
		RedirectURL:  o.cfg.RedirectURL,
		Endpoint:     o.provider.Endpoint(),
		Scopes:       o.cfg.Scopes,
	}
	return o.provider.Verifier(&oidc.Config{ClientID: o.cfg.ClientID, Now: o.now}), oc, nil
}

// handler serves /auth/login, /auth/callback and /auth/logout (below the base path).
func (o *oidcAuth) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(o.base+"/auth/login", o.login)
	mux.HandleFunc(o.base+"/auth/callback", o.callback)
	mux.HandleFunc(o.base+"/auth/logout", o.logout)
	for _, f := range []string{"style.css", "theme.js"} {
		mux.HandleFunc(o.base+"/auth/"+f, func(w http.ResponseWriter, r *http.Request) {
			http.ServeFileFS(w, r, o.web, f)
		})
	}
	return mux
}

func (o *oidcAuth) login(w http.ResponseWriter, r *http.Request) {
	_, oc, err := o.endpoints(r.Context())
	if err != nil {
		log.Printf("auth.oidc: %v", err)
		o.page(w, http.StatusBadGateway, "Sign-in is unavailable", "The identity provider can't be reached right now. Try again in a moment.", true)
		return
	}
	st := loginState{
		State:    randomString(),
		Nonce:    randomString(),
		Verifier: oauth2.GenerateVerifier(),
		Next:     o.safeNext(r.URL.Query().Get("next")),
		Expires:  o.now().Add(loginTTL).Unix(),
	}
	o.setCookie(w, loginCookie, o.codec.seal(st), loginTTL)
	http.Redirect(w, r, oc.AuthCodeURL(st.State, oidc.Nonce(st.Nonce), oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

func (o *oidcAuth) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var st loginState
	c, err := r.Cookie(loginCookie)
	if err != nil || o.codec.open(c.Value, &st) != nil || st.Expires < o.now().Unix() {
		o.page(w, http.StatusBadRequest, "Sign-in expired", "The sign-in took too long or was started in another browser. Please try again.", true)
		return
	}
	o.clearCookie(w, loginCookie)
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(st.State)) != 1 {
		o.page(w, http.StatusBadRequest, "Sign-in failed", "The sign-in response didn't match this browser's request. Please try again.", true)
		return
	}
	if e := q.Get("error"); e != "" {
		log.Printf("auth.oidc: provider returned %s: %s", e, q.Get("error_description"))
		o.page(w, http.StatusForbidden, "Sign-in failed", "The identity provider refused the sign-in ("+e+").", true)
		return
	}

	verifier, oc, err := o.endpoints(r.Context())
	if err != nil {
		log.Printf("auth.oidc: %v", err)
		o.page(w, http.StatusBadGateway, "Sign-in is unavailable", "The identity provider can't be reached right now. Try again in a moment.", true)
		return
	}
	ctx := oidc.ClientContext(r.Context(), o.http)
	tok, err := oc.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		log.Printf("auth.oidc: code exchange: %v", err)
		o.page(w, http.StatusBadGateway, "Sign-in failed", "The sign-in couldn't be completed. Check the dashboard log for details.", true)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		log.Printf("auth.oidc: token response has no id_token")
		o.page(w, http.StatusBadGateway, "Sign-in failed", "The identity provider didn't return an ID token.", true)
		return
	}
	idt, err := verifier.Verify(ctx, raw)
	if err != nil {
		log.Printf("auth.oidc: invalid ID token: %v", err)
		o.page(w, http.StatusUnauthorized, "Sign-in failed", "The identity provider's response couldn't be verified.", true)
		return
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(st.Nonce)) != 1 {
		log.Printf("auth.oidc: ID token nonce mismatch")
		o.page(w, http.StatusUnauthorized, "Sign-in failed", "The identity provider's response couldn't be verified.", true)
		return
	}
	var claims map[string]any
	if err := idt.Claims(&claims); err != nil {
		log.Printf("auth.oidc: reading claims: %v", err)
		o.page(w, http.StatusUnauthorized, "Sign-in failed", "The identity provider's response couldn't be read.", true)
		return
	}
	u, ok, why := o.authorize(claims)
	if !ok {
		log.Printf("auth.oidc: denied %q (%s): %s", u.Email, u.Subject, why)
		o.page(w, http.StatusForbidden, "No access", "You signed in as "+displayName(u)+", but that account isn't allowed to use this dashboard. "+why, false)
		return
	}
	o.setCookie(w, sessionCookie, o.codec.seal(session{User: u, Expires: o.now().Add(o.ttl).Unix()}), o.ttl)
	log.Printf("auth.oidc: signed in %q (%s)", u.Email, u.Subject)
	http.Redirect(w, r, st.Next, http.StatusFound)
}

func (o *oidcAuth) logout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	o.clearCookie(w, sessionCookie)
	// A page rather than a redirect home: going home would sign straight back
	// in while the provider's own session is still active.
	o.page(w, http.StatusOK, "Signed out", "You're signed out of this dashboard. You may still be signed in at your identity provider.", true)
}

// current returns the signed-in user, if the request carries a valid session.
func (o *oidcAuth) current(r *http.Request) (user, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return user{}, false
	}
	var s session
	if o.codec.open(c.Value, &s) != nil || s.Expires < o.now().Unix() || s.User.Subject == "" {
		return user{}, false
	}
	return s.User, true
}

// authorize applies the allow rules to the ID token's claims.
func (o *oidcAuth) authorize(claims map[string]any) (user, bool, string) {
	str := func(k string) string { s, _ := claims[k].(string); return s }
	u := user{Subject: str("sub"), Email: strings.ToLower(str("email")), Name: str("name")}
	if u.Name == "" {
		u.Name = str("preferred_username")
	}
	if u.Subject == "" {
		return u, false, "The ID token has no subject."
	}
	if o.cfg.AllowAllUsers {
		return u, true, ""
	}
	verified, hasVerified := claims["email_verified"].(bool)
	emailOK := u.Email != "" && (verified || !hasVerified || o.cfg.AllowUnverifiedEmail)
	if emailOK {
		for _, e := range o.cfg.AllowedEmails {
			if strings.EqualFold(e, u.Email) {
				return u, true, ""
			}
		}
		if at := strings.LastIndex(u.Email, "@"); at >= 0 {
			for _, d := range o.cfg.AllowedDomains {
				if strings.EqualFold(strings.TrimPrefix(d, "@"), u.Email[at+1:]) {
					return u, true, ""
				}
			}
		}
	}
	for _, g := range groups(claims[o.cfg.GroupsClaim]) {
		for _, want := range o.cfg.AllowedGroups {
			if g == want {
				return u, true, ""
			}
		}
	}
	if u.Email != "" && !emailOK && (len(o.cfg.AllowedEmails) > 0 || len(o.cfg.AllowedDomains) > 0) {
		return u, false, "The provider says this email address isn't verified."
	}
	return u, false, "Ask the administrator to add your email address or group."
}

// groups reads a groups claim, which providers send as a list or a single string.
func groups(v any) []string {
	switch g := v.(type) {
	case string:
		return []string{g}
	case []any:
		out := make([]string, 0, len(g))
		for _, x := range g {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// safeNext keeps the after-login redirect on this dashboard: a path below the
// base path, never another host ("//evil", "/\evil", "https://evil").
func (o *oidcAuth) safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n") {
		return o.home()
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" || u.Scheme != "" {
		return o.home()
	}
	if o.base != "" && next != o.base && !strings.HasPrefix(next, o.base+"/") {
		return o.home()
	}
	if strings.HasPrefix(next, o.base+"/auth/") {
		return o.home()
	}
	return next
}

// unauthenticated sends browsers to sign in and gives API callers a 401.
func (o *oidcAuth) unauthenticated(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/api/") && strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, o.loginPath()+"?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
		return
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "sign-in required", "login": o.loginPath()})
}

func (o *oidcAuth) setCookie(w http.ResponseWriter, name, value string, ttl time.Duration) {
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: o.home(), MaxAge: int(ttl / time.Second),
		HttpOnly: true, Secure: o.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (o *oidcAuth) clearCookie(w http.ResponseWriter, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: o.home(), MaxAge: -1, HttpOnly: true, Secure: o.secure, SameSite: http.SameSiteLaxMode})
}

var authPage = template.Must(template.New("auth").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} · Blocky Dashboard</title><link rel="stylesheet" href="{{.Assets}}style.css"><script src="{{.Assets}}theme.js"></script></head>
<body><main class="page auth-page"><article class="panel auth-card">
<h2>{{.Title}}</h2><p class="muted">{{.Message}}</p>
{{if .SignIn}}<p><a class="auth-button" href="{{.Login}}">Sign in</a></p>{{end}}
</article></main></body></html>`))

func (o *oidcAuth) page(w http.ResponseWriter, status int, title, msg string, signIn bool) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", contentSecurityPolicy)
	w.WriteHeader(status)
	_ = authPage.Execute(w, map[string]any{"Title": title, "Message": msg, "SignIn": signIn, "Login": o.loginPath(), "Assets": o.base + "/auth/"})
}

func displayName(u user) string {
	if u.Email != "" {
		return u.Email
	}
	if u.Name != "" {
		return u.Name
	}
	return u.Subject
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func randomString() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// codec encrypts and authenticates cookie values with AES-256-GCM.
type codec struct{ aead cipher.AEAD }

func newCodec(secret string) (*codec, error) {
	key := sha256.Sum256([]byte("blocky-dashboard cookie v1\x00" + secret))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &codec{aead: aead}, nil
}

func (c *codec) seal(v any) string {
	plain, err := json.Marshal(v)
	if err != nil {
		panic(err) // only fixed structs are sealed
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(c.aead.Seal(nonce, nonce, plain, nil))
}

func (c *codec) open(s string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) < c.aead.NonceSize() {
		return errors.New("bad cookie")
	}
	plain, err := c.aead.Open(nil, b[:c.aead.NonceSize()], b[c.aead.NonceSize():], nil)
	if err != nil {
		return errors.New("bad cookie")
	}
	return json.Unmarshal(plain, v)
}
