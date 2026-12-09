package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
)

type Config struct {
	Listen string       `json:"listen"`
	Blocky BlockyConfig `json:"blocky"`
	// Instances lists several Blocky servers. When empty, Blocky and QueryLog
	// describe a single instance named after UI.Instance.
	Instances []InstanceConfig `json:"instances"`
	UI        UIConfig         `json:"ui"`
	Auth      AuthConfig       `json:"auth"`
	QueryLog  QueryLogConfig   `json:"queryLog"`
}

type InstanceConfig struct {
	Name string `json:"name"`
	BlockyConfig
	QueryLog QueryLogConfig `json:"queryLog"`
}

type BlockyConfig struct {
	URL     string            `json:"url"`
	Token   string            `json:"token"`
	Headers map[string]string `json:"headers"`
}

type UIConfig struct {
	Title              string `json:"title"`
	Instance           string `json:"instance"`
	BasePath           string `json:"basePath"`
	AutoRefreshSeconds int    `json:"autoRefreshSeconds"`
}

type AuthConfig struct {
	Enabled  bool   `json:"enabled"`
	Username string `json:"username"`
	Password string `json:"password"`
	// HeaderToken allows a reverse proxy to authenticate requests by supplying
	// X-Blocky-Dashboard-Token. Keep it empty unless a trusted proxy strips it.
	HeaderToken string `json:"headerToken"`
	// OIDC signs browser users in with an OpenID Connect provider. It is on
	// when Issuer is set, and can be combined with the methods above.
	OIDC OIDCConfig `json:"oidc"`
}

type OIDCConfig struct {
	Issuer       string `json:"issuer"` // e.g. https://auth.example.com/realms/home
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret"` // empty for a public client (PKCE only)
	// RedirectURL is registered with the provider: this dashboard's public
	// address plus <basePath>/auth/callback.
	RedirectURL string   `json:"redirectURL"`
	Scopes      []string `json:"scopes"` // default openid, profile, email

	// Who may sign in. A user matching any rule gets in; at least one rule,
	// or AllowAllUsers, is required.
	AllowedEmails  []string `json:"allowedEmails"`
	AllowedDomains []string `json:"allowedDomains"` // email domains, e.g. example.com
	AllowedGroups  []string `json:"allowedGroups"`
	GroupsClaim    string   `json:"groupsClaim"` // default "groups"
	AllowAllUsers  bool     `json:"allowAllUsers"`
	// AllowUnverifiedEmail accepts emails the provider marks as unverified
	// for the email and domain rules.
	AllowUnverifiedEmail bool `json:"allowUnverifiedEmail"`

	// SessionSecret encrypts the session cookie; at least 32 characters.
	// When empty a random one is made at startup, so sessions end on restart
	// and replicas don't share them.
	SessionSecret string `json:"sessionSecret"`
	SessionHours  int    `json:"sessionHours"` // default 12
}

// Enabled reports whether OIDC sign-in is configured.
func (o OIDCConfig) Enabled() bool { return o.Issuer != "" }

// CallbackPath is the path the provider redirects back to.
func CallbackPath(basePath string) string { return strings.TrimRight(basePath, "/") + "/auth/callback" }

type QueryLogConfig struct {
	// Enabled switches the query log off without removing its settings.
	// Unset means on when type and target are set.
	Enabled *bool `json:"enabled,omitempty"`
	// Type is Blocky's queryLog.type (csv, csv-client, mysql, postgresql or
	// timescale), or http for a JSON log server running next to Blocky.
	Type string `json:"type"`
	// Target is the log directory for csv, the connection string (DSN) for a
	// database, or the log server's URL for http.
	Target string `json:"target"`
	// Token is sent to an http log server as "Authorization: Bearer <token>".
	Token string `json:"token,omitempty"`
	Days  int    `json:"days"` // days to search, including today
	// Hostname limits a database shared by several Blocky servers to the
	// entries written by this one: an SQL LIKE pattern on its hostname column.
	Hostname string `json:"hostname"`
}

// IsEnabled reports whether the query log is switched on (it may still be
// unconfigured).
func (q QueryLogConfig) IsEnabled() bool { return q.Enabled == nil || *q.Enabled }

// KnownQueryLogType reports whether the dashboard can read this Blocky
// query log type.
func KnownQueryLogType(t string) bool {
	switch strings.ToLower(t) {
	case "csv", "csv-client", "http":
		return true
	}
	return IsDatabaseQueryLog(t)
}

// IsHTTPQueryLog reports whether entries come from a JSON log server.
func IsHTTPQueryLog(t string) bool { return strings.EqualFold(t, "http") }

// IsDatabaseQueryLog reports whether the type stores entries in a database
// reached over the network, rather than in local files.
func IsDatabaseQueryLog(t string) bool {
	switch strings.ToLower(t) {
	case "mysql", "postgresql", "postgres", "timescale":
		return true
	}
	return false
}

// BasicEnabled reports whether Basic Auth logins are accepted: only when both
// a username and a password are configured. A username alone (the chart's
// default "admin") never enables it, so empty credentials can't match.
func (a AuthConfig) BasicEnabled() bool { return a.Username != "" && a.Password != "" }

func Load(path string) (Config, error) {
	cfg := Config{
		Listen: "127.0.0.1:3001",
		Blocky: BlockyConfig{URL: "http://127.0.0.1:4000"},
		UI: UIConfig{
			Title:              "Blocky Dashboard",
			AutoRefreshSeconds: 30,
		},
		QueryLog: QueryLogConfig{Type: "", Days: 1},
	}
	if path == "" {
		return cfg, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate rejects configurations that would run with unsafe or unusable settings.
func (c Config) Validate() error {
	if a := c.Auth; a.Enabled {
		if !a.BasicEnabled() && a.HeaderToken == "" && !a.OIDC.Enabled() {
			return errors.New("auth is enabled but none of auth.password, auth.headerToken or auth.oidc is set")
		}
		if a.OIDC.Enabled() {
			if err := a.OIDC.validate(c.UI.BasePath); err != nil {
				return fmt.Errorf("auth.oidc: %w", err)
			}
		}
		if a.Password != "" && a.Username == "" {
			return errors.New("auth.password is set but auth.username is empty")
		}
		if a.Password == "change-me" {
			return errors.New("auth is enabled with the example password; set auth.password")
		}
	}
	if b := c.UI.BasePath; b != "" && !strings.HasPrefix(b, "/") {
		return errors.New("ui.basePath must start with /")
	}
	for _, in := range c.ResolvedInstances() {
		if q := in.QueryLog; q.IsEnabled() && q.Type != "" && !KnownQueryLogType(q.Type) {
			return fmt.Errorf("instance %q: unsupported queryLog.type %q (use csv, csv-client, mysql, postgresql, timescale or http)", in.Name, q.Type)
		}
	}
	seen := map[string]string{}
	for i, in := range c.Instances {
		if strings.TrimSpace(in.Name) == "" {
			return fmt.Errorf("instances[%d]: name is required", i)
		}
		if in.URL == "" {
			return fmt.Errorf("instance %q: url is required", in.Name)
		}
		id := Slug(in.Name)
		if prev, ok := seen[id]; ok {
			return fmt.Errorf("instance names %q and %q are too similar", prev, in.Name)
		}
		seen[id] = in.Name
	}
	return nil
}

// ResolvedInstances returns the configured instances, falling back to the
// single top-level blocky/queryLog settings.
func (c Config) ResolvedInstances() []InstanceConfig {
	if len(c.Instances) > 0 {
		return c.Instances
	}
	name := c.UI.Instance
	if name == "" {
		name = "blocky"
	}
	return []InstanceConfig{{Name: name, BlockyConfig: c.Blocky, QueryLog: c.QueryLog}}
}

// Environment variables that override secrets in the config file, so they can
// be injected from a secret store instead of written into config.json.
const (
	EnvAuthPassword    = "BLOCKY_DASHBOARD_AUTH_PASSWORD"
	EnvAuthHeaderToken = "BLOCKY_DASHBOARD_AUTH_HEADER_TOKEN"
	EnvBlockyToken     = "BLOCKY_DASHBOARD_BLOCKY_TOKEN"
	EnvQueryLogTarget  = "BLOCKY_DASHBOARD_QUERYLOG_TARGET"
	EnvQueryLogToken   = "BLOCKY_DASHBOARD_QUERYLOG_TOKEN"
	EnvOIDCSecret      = "BLOCKY_DASHBOARD_OIDC_CLIENT_SECRET"
	EnvSessionSecret   = "BLOCKY_DASHBOARD_OIDC_SESSION_SECRET"
)

// ApplyEnv overrides secrets with non-empty environment variables: the auth
// password and header token, the single-instance Blocky token and query log
// target, and each instance's token and query log target from
// InstanceTokenEnv(name) and InstanceQueryLogTargetEnv(name). The query log
// target is a secret when it is a database connection string.
func (c *Config) ApplyEnv(getenv func(string) string) {
	set := func(dst *string, key string) {
		if v := getenv(key); v != "" {
			*dst = v
		}
	}
	set(&c.Auth.Password, EnvAuthPassword)
	set(&c.Auth.HeaderToken, EnvAuthHeaderToken)
	set(&c.Auth.OIDC.ClientSecret, EnvOIDCSecret)
	set(&c.Auth.OIDC.SessionSecret, EnvSessionSecret)
	set(&c.Blocky.Token, EnvBlockyToken)
	set(&c.QueryLog.Target, EnvQueryLogTarget)
	set(&c.QueryLog.Token, EnvQueryLogToken)
	for i := range c.Instances {
		set(&c.Instances[i].Token, InstanceTokenEnv(c.Instances[i].Name))
		set(&c.Instances[i].QueryLog.Target, InstanceQueryLogTargetEnv(c.Instances[i].Name))
		set(&c.Instances[i].QueryLog.Token, InstanceQueryLogTokenEnv(c.Instances[i].Name))
	}
}

// InstanceTokenEnv names the variable holding an instance's Blocky token:
// "Home DNS" → BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_TOKEN.
func InstanceTokenEnv(name string) string { return instanceEnv(name, "TOKEN") }

// InstanceQueryLogTargetEnv names the variable holding an instance's query
// log target: "Home DNS" → BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_QUERYLOG_TARGET.
func InstanceQueryLogTargetEnv(name string) string { return instanceEnv(name, "QUERYLOG_TARGET") }

// InstanceQueryLogTokenEnv names the variable holding an instance's query log
// server token: "Home DNS" → BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_QUERYLOG_TOKEN.
func InstanceQueryLogTokenEnv(name string) string { return instanceEnv(name, "QUERYLOG_TOKEN") }

func instanceEnv(name, suffix string) string {
	return "BLOCKY_DASHBOARD_INSTANCE_" + strings.ToUpper(strings.ReplaceAll(Slug(name), "-", "_")) + "_" + suffix
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

// Slug turns an instance name into the stable id used in URLs.
func Slug(name string) string {
	s := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if s == "" {
		s = "instance"
	}
	return s
}

func (o OIDCConfig) validate(basePath string) error {
	iss, err := url.Parse(o.Issuer)
	if err != nil || iss.Host == "" || (iss.Scheme != "https" && !(iss.Scheme == "http" && isLocalHost(iss.Hostname()))) {
		return errors.New("issuer must be an https URL (http only for localhost)")
	}
	if o.ClientID == "" {
		return errors.New("clientId is required")
	}
	ru, err := url.Parse(o.RedirectURL)
	if err != nil || ru.Host == "" || (ru.Scheme != "https" && ru.Scheme != "http") {
		return errors.New("redirectURL must be an absolute URL, e.g. https://dns.example.com/auth/callback")
	}
	if want := CallbackPath(basePath); ru.Path != want {
		return fmt.Errorf("redirectURL path must be %s (ui.basePath plus /auth/callback), not %q", want, ru.Path)
	}
	if !o.AllowAllUsers && len(o.AllowedEmails)+len(o.AllowedDomains)+len(o.AllowedGroups) == 0 {
		return errors.New("set allowedEmails, allowedDomains or allowedGroups, or allowAllUsers to let anyone the provider signs in")
	}
	if o.SessionSecret != "" && len(o.SessionSecret) < 32 {
		return errors.New("sessionSecret must be at least 32 characters")
	}
	if o.SessionHours < 0 {
		return errors.New("sessionHours must not be negative")
	}
	return nil
}

func isLocalHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
