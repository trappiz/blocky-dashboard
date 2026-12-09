package server

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/trappiz/blocky-dashboard/internal/config"
)

// fakeIdP is a minimal OpenID Connect provider: discovery, JWKS and a token
// endpoint that checks the PKCE verifier and returns a signed ID token.
type fakeIdP struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	signer jose.Signer

	mu        sync.Mutex
	codes     map[string]codeGrant // code → what it was issued for
	claims    map[string]any       // claims for the next ID token
	badNonce  bool                 // issue a token with the wrong nonce
	wrongKey  bool                 // sign with a key not in the JWKS
	exchanges int
}

type codeGrant struct{ nonce, challenge string }

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "k1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &fakeIdP{key: key, signer: signer, codes: map[string]codeGrant{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                p.srv.URL,
			"authorization_endpoint":                p.srv.URL + "/authorize",
			"token_endpoint":                        p.srv.URL + "/token",
			"jwks_uri":                              p.srv.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("/token", p.token)
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// authorize plays the user approving the sign-in: it records the request's
// nonce and PKCE challenge and returns a code for the callback.
func (p *fakeIdP) authorize(t *testing.T, authURL string) (code, state string) {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil || !strings.HasPrefix(authURL, p.srv.URL+"/authorize") {
		t.Fatalf("login did not redirect to the provider: %q", authURL)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		t.Fatalf("login request has no PKCE challenge: %s", u.RawQuery)
	}
	if q.Get("nonce") == "" || q.Get("state") == "" || !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("login request lacks nonce, state or openid scope: %s", u.RawQuery)
	}
	code = randomString()
	p.mu.Lock()
	p.codes[code] = codeGrant{nonce: q.Get("nonce"), challenge: q.Get("code_challenge")}
	p.mu.Unlock()
	return code, q.Get("state")
}

func (p *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.exchanges++
	g, ok := p.codes[r.PostForm.Get("code")]
	delete(p.codes, r.PostForm.Get("code"))
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
		return
	}
	claims := map[string]any{
		"iss": p.srv.URL, "aud": "dash", "sub": "user-1", "nonce": g.nonce,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	for k, v := range p.claims {
		claims[k] = v
	}
	if p.badNonce {
		claims["nonce"] = "not-the-nonce"
	}
	signer := p.signer
	if p.wrongKey {
		other, _ := rsa.GenerateKey(rand.Reader, 2048)
		signer, _ = jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: other, KeyID: "k1"}}, nil)
	}
	payload, _ := json.Marshal(claims)
	jws, err := signer.Sign(payload)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	idt, _ := jws.CompactSerialize()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600, "id_token": idt})
}

func newOIDCServer(t *testing.T, p *fakeIdP, base string, mutate func(*config.OIDCConfig)) (*Server, http.Handler) {
	t.Helper()
	oc := config.OIDCConfig{
		Issuer: p.srv.URL, ClientID: "dash", ClientSecret: "client-secret",
		RedirectURL:   "https://dns.example.com" + config.CallbackPath(base),
		AllowedGroups: []string{"dns-admins"},
		SessionSecret: strings.Repeat("s", 32),
	}
	if mutate != nil {
		mutate(&oc)
	}
	s, _ := newTestServer(t, base)
	s.cfg.Auth = config.AuthConfig{Enabled: true, OIDC: oc}
	o, err := newOIDC(oc, base)
	if err != nil {
		t.Fatal(err)
	}
	o.web = testWeb
	s.oidc = o
	return s, s.Handler()
}

func cookie(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// signIn runs login → provider → callback and returns the callback response.
func signIn(t *testing.T, h http.Handler, p *fakeIdP, base, next string) *httptest.ResponseRecorder {
	t.Helper()
	login := do(h, http.MethodGet, base+"/auth/login?next="+url.QueryEscape(next), nil)
	if login.Code != http.StatusFound {
		t.Fatalf("login: got %d %s", login.Code, login.Body)
	}
	lc := cookie(login, loginCookie)
	if lc == nil || !lc.HttpOnly || !lc.Secure || lc.SameSite != http.SameSiteLaxMode {
		t.Fatalf("login cookie missing or not HttpOnly/Secure/Lax: %+v", lc)
	}
	code, state := p.authorize(t, login.Header().Get("Location"))
	return do(h, http.MethodGet, base+"/auth/callback?code="+code+"&state="+state, map[string]string{"Cookie": lc.Name + "=" + lc.Value})
}

func TestOIDCSignInFlow(t *testing.T) {
	p := newFakeIdP(t)
	p.claims = map[string]any{"email": "Ann@Example.com", "email_verified": true, "name": "Ann", "groups": []string{"staff", "dns-admins"}}
	_, h := newOIDCServer(t, p, "/dns/", nil)

	// Not signed in: pages go to sign-in, API calls get a JSON 401.
	page := do(h, http.MethodGet, "/dns/", map[string]string{"Accept": "text/html"})
	if page.Code != http.StatusFound || !strings.HasPrefix(page.Header().Get("Location"), "/dns/auth/login?next=") {
		t.Fatalf("page without session: got %d %q", page.Code, page.Header().Get("Location"))
	}
	api := do(h, http.MethodGet, "/dns/api/config", nil)
	if api.Code != http.StatusUnauthorized || !strings.Contains(api.Body.String(), `"login":"/dns/auth/login"`) || api.Header().Get("WWW-Authenticate") != "" {
		t.Fatalf("api without session: got %d %s (challenge %q)", api.Code, api.Body, api.Header().Get("WWW-Authenticate"))
	}

	cb := signIn(t, h, p, "/dns", "/dns/#home")
	if cb.Code != http.StatusFound || cb.Header().Get("Location") != "/dns/#home" {
		t.Fatalf("callback: got %d %q %s", cb.Code, cb.Header().Get("Location"), cb.Body)
	}
	sc := cookie(cb, sessionCookie)
	if sc == nil || !sc.HttpOnly || !sc.Secure || sc.Path != "/dns/" {
		t.Fatalf("session cookie missing or weak: %+v", sc)
	}
	if lc := cookie(cb, loginCookie); lc == nil || lc.MaxAge >= 0 {
		t.Fatal("callback should clear the login cookie")
	}

	withSession := map[string]string{"Cookie": sessionCookie + "=" + sc.Value}
	cfg := do(h, http.MethodGet, "/dns/api/config", withSession)
	if cfg.Code != http.StatusOK || !strings.Contains(cfg.Body.String(), `"email":"ann@example.com"`) || !strings.Contains(cfg.Body.String(), `"logout":"/dns/auth/logout"`) {
		t.Fatalf("api with session: got %d %s", cfg.Code, cfg.Body)
	}

	// Tampered session: not accepted.
	tampered := sc.Value[:len(sc.Value)-2] + "AA"
	if rec := do(h, http.MethodGet, "/dns/api/config", map[string]string{"Cookie": sessionCookie + "=" + tampered}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered session accepted: %d", rec.Code)
	}

	// Sign-out clears the session cookie.
	out := do(h, http.MethodPost, "/dns/auth/logout", withSession)
	if c := cookie(out, sessionCookie); out.Code != http.StatusOK || c == nil || c.MaxAge >= 0 {
		t.Fatalf("logout: got %d, cookie %+v", out.Code, c)
	}

	// Sign-in pages get their stylesheet without a session.
	if rec := do(h, http.MethodGet, "/dns/auth/style.css", nil); rec.Code != http.StatusOK {
		t.Fatalf("auth style.css: got %d", rec.Code)
	}
}

func TestOIDCSessionExpires(t *testing.T) {
	p := newFakeIdP(t)
	p.claims = map[string]any{"groups": []string{"dns-admins"}}
	s, h := newOIDCServer(t, p, "/", func(c *config.OIDCConfig) { c.SessionHours = 1 })
	sc := cookie(signIn(t, h, p, "", "/"), sessionCookie)
	if sc == nil {
		t.Fatal("no session")
	}
	s.oidc.now = func() time.Time { return time.Now().Add(61 * time.Minute) }
	if rec := do(h, http.MethodGet, "/api/config", map[string]string{"Cookie": sessionCookie + "=" + sc.Value}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired session accepted: %d", rec.Code)
	}
}

func TestOIDCRejections(t *testing.T) {
	cases := []struct {
		name   string
		claims map[string]any
		mutate func(*config.OIDCConfig)
		idp    func(*fakeIdP)
		want   int
	}{
		{"not in an allowed group", map[string]any{"groups": []string{"staff"}}, nil, nil, http.StatusForbidden},
		{"group claim as a single string", map[string]any{"groups": "dns-admins"}, nil, nil, http.StatusFound},
		{"allowed email", map[string]any{"email": "bob@example.com", "email_verified": true}, func(c *config.OIDCConfig) { c.AllowedEmails = []string{"BOB@example.com"} }, nil, http.StatusFound},
		{"unverified email", map[string]any{"email": "bob@example.com", "email_verified": false}, func(c *config.OIDCConfig) { c.AllowedEmails = []string{"bob@example.com"} }, nil, http.StatusForbidden},
		{"unverified email allowed", map[string]any{"email": "bob@example.com", "email_verified": false}, func(c *config.OIDCConfig) {
			c.AllowedEmails = []string{"bob@example.com"}
			c.AllowUnverifiedEmail = true
		}, nil, http.StatusFound},
		{"allowed domain", map[string]any{"email": "eve@corp.example", "email_verified": true}, func(c *config.OIDCConfig) { c.AllowedDomains = []string{"@corp.example"} }, nil, http.StatusFound},
		{"lookalike domain", map[string]any{"email": "eve@evilcorp.example", "email_verified": true}, func(c *config.OIDCConfig) { c.AllowedDomains = []string{"corp.example"} }, nil, http.StatusForbidden},
		{"wrong nonce", map[string]any{"groups": []string{"dns-admins"}}, nil, func(p *fakeIdP) { p.badNonce = true }, http.StatusUnauthorized},
		{"token signed with another key", map[string]any{"groups": []string{"dns-admins"}}, nil, func(p *fakeIdP) { p.wrongKey = true }, http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newFakeIdP(t)
			p.claims = c.claims
			if c.idp != nil {
				c.idp(p)
			}
			_, h := newOIDCServer(t, p, "/", c.mutate)
			rec := signIn(t, h, p, "", "/")
			if rec.Code != c.want {
				t.Fatalf("got %d, want %d: %s", rec.Code, c.want, rec.Body)
			}
			if got := cookie(rec, sessionCookie) != nil; got != (c.want == http.StatusFound) {
				t.Fatalf("session cookie set = %v for status %d", got, rec.Code)
			}
		})
	}
}

func TestOIDCCallbackChecksState(t *testing.T) {
	p := newFakeIdP(t)
	p.claims = map[string]any{"groups": []string{"dns-admins"}}
	_, h := newOIDCServer(t, p, "/", nil)
	login := do(h, http.MethodGet, "/auth/login", nil)
	lc := cookie(login, loginCookie)
	code, _ := p.authorize(t, login.Header().Get("Location"))

	// A forged state (login CSRF), and a callback with no login cookie at all.
	if rec := do(h, http.MethodGet, "/auth/callback?code="+code+"&state=forged", map[string]string{"Cookie": lc.Name + "=" + lc.Value}); rec.Code != http.StatusBadRequest || cookie(rec, sessionCookie) != nil {
		t.Fatalf("forged state: got %d", rec.Code)
	}
	if rec := do(h, http.MethodGet, "/auth/callback?code="+code+"&state=x", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("callback without login cookie: got %d", rec.Code)
	}
	if p.exchanges != 0 {
		t.Fatalf("code was exchanged %d times despite the bad state", p.exchanges)
	}
}

func TestOIDCSafeNext(t *testing.T) {
	o := &oidcAuth{base: "/dns"}
	for in, want := range map[string]string{
		"":                      "/dns/",
		"/dns/":                 "/dns/",
		"/dns/?x=1#a":           "/dns/?x=1#a",
		"//evil.example/":       "/dns/",
		"/\\evil.example":       "/dns/",
		"https://evil.example/": "/dns/",
		"/other/":               "/dns/",
		"/dnsfoo":               "/dns/",
		"/dns/auth/login":       "/dns/",
		"/dns/\r\nSet-Cookie:x": "/dns/",
		"javascript:alert(1)":   "/dns/",
		"/dns/../../evil":       "/dns/../../evil", // stays a path on this host
	} {
		if got := o.safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
