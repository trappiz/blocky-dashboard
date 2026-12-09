package config

import "testing"

func TestResolvedInstancesFallsBackToSingleBlocky(t *testing.T) {
	c := Config{Blocky: BlockyConfig{URL: "http://a"}, UI: UIConfig{Instance: "home-dns"}, QueryLog: QueryLogConfig{Type: "csv"}}
	got := c.ResolvedInstances()
	if len(got) != 1 || got[0].Name != "home-dns" || got[0].URL != "http://a" || got[0].QueryLog.Type != "csv" {
		t.Fatalf("unexpected fallback: %+v", got)
	}

	c.Instances = []InstanceConfig{{Name: "one", BlockyConfig: BlockyConfig{URL: "http://1"}}, {Name: "two", BlockyConfig: BlockyConfig{URL: "http://2"}}}
	if got := c.ResolvedInstances(); len(got) != 2 || got[1].URL != "http://2" {
		t.Fatalf("instances not used: %+v", got)
	}
}

func TestValidateInstances(t *testing.T) {
	for name, in := range map[string][]InstanceConfig{
		"missing name": {{BlockyConfig: BlockyConfig{URL: "http://1"}}},
		"missing url":  {{Name: "one"}},
		"same slug":    {{Name: "DNS 1", BlockyConfig: BlockyConfig{URL: "http://1"}}, {Name: "dns-1", BlockyConfig: BlockyConfig{URL: "http://2"}}},
	} {
		if err := (Config{Instances: in}).Validate(); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
	ok := []InstanceConfig{{Name: "DNS 1", BlockyConfig: BlockyConfig{URL: "http://1"}}, {Name: "DNS 2", BlockyConfig: BlockyConfig{URL: "http://2"}}}
	if err := (Config{Instances: ok}).Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{"DNS One": "dns-one", "  pi.hole #2 ": "pi-hole-2", "!!!": "instance"} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestApplyEnv(t *testing.T) {
	env := map[string]string{
		EnvAuthPassword: "s3cret",
		EnvBlockyToken:  "single",
		"BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_TOKEN": "home",
	}
	c := Config{
		Auth:   AuthConfig{Password: "from-file", HeaderToken: "keep"},
		Blocky: BlockyConfig{Token: "old"},
		Instances: []InstanceConfig{
			{Name: "Home DNS", BlockyConfig: BlockyConfig{URL: "http://1"}},
			{Name: "office", BlockyConfig: BlockyConfig{URL: "http://2", Token: "file-token"}},
		},
	}
	c.ApplyEnv(func(k string) string { return env[k] })
	if c.Auth.Password != "s3cret" || c.Auth.HeaderToken != "keep" || c.Blocky.Token != "single" {
		t.Fatalf("top-level overrides wrong: %+v %+v", c.Auth, c.Blocky)
	}
	if c.Instances[0].Token != "home" || c.Instances[1].Token != "file-token" {
		t.Fatalf("instance tokens wrong: %+v", c.Instances)
	}
}

func TestInstanceTokenEnv(t *testing.T) {
	if got := InstanceTokenEnv("pi.hole #2"); got != "BLOCKY_DASHBOARD_INSTANCE_PI_HOLE_2_TOKEN" {
		t.Fatalf("got %q", got)
	}
}

func TestQueryLogTargetFromEnv(t *testing.T) {
	c := Config{
		QueryLog:  QueryLogConfig{Type: "postgresql"},
		Instances: []InstanceConfig{{Name: "Home DNS", QueryLog: QueryLogConfig{Type: "mysql"}}},
	}
	env := map[string]string{
		EnvQueryLogTarget: "postgres://single",
		"BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_QUERYLOG_TARGET": "user:pw@tcp(db:3306)/blocky",
	}
	c.ApplyEnv(func(k string) string { return env[k] })
	if c.QueryLog.Target != "postgres://single" || c.Instances[0].QueryLog.Target != "user:pw@tcp(db:3306)/blocky" {
		t.Fatalf("targets not applied: %q, %q", c.QueryLog.Target, c.Instances[0].QueryLog.Target)
	}
}

func TestValidateRejectsUnknownQueryLogType(t *testing.T) {
	c := Config{QueryLog: QueryLogConfig{Type: "sqlite", Target: "/data/blocky.db"}}
	if err := c.Validate(); err == nil {
		t.Fatal("sqlite should be rejected")
	}
	off := false
	c.QueryLog.Enabled = &off
	if err := c.Validate(); err != nil {
		t.Fatalf("a disabled query log should not be validated: %v", err)
	}
}

func TestApplyEnvQueryLogToken(t *testing.T) {
	env := map[string]string{
		EnvQueryLogToken: "top",
		"BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_QUERYLOG_TOKEN": "home",
	}
	c := Config{Instances: []InstanceConfig{{Name: "Home DNS"}, {Name: "office", QueryLog: QueryLogConfig{Token: "file"}}}}
	c.ApplyEnv(func(k string) string { return env[k] })
	if c.QueryLog.Token != "top" || c.Instances[0].QueryLog.Token != "home" || c.Instances[1].QueryLog.Token != "file" {
		t.Fatalf("query log tokens wrong: %q %q %q", c.QueryLog.Token, c.Instances[0].QueryLog.Token, c.Instances[1].QueryLog.Token)
	}
	if got := InstanceQueryLogTokenEnv("Home DNS"); got != "BLOCKY_DASHBOARD_INSTANCE_HOME_DNS_QUERYLOG_TOKEN" {
		t.Fatalf("got %q", got)
	}
}

func TestValidateAuth(t *testing.T) {
	cases := []struct {
		name string
		auth AuthConfig
		ok   bool
	}{
		{"off", AuthConfig{}, true},
		{"basic", AuthConfig{Enabled: true, Username: "admin", Password: "pw"}, true},
		{"token only", AuthConfig{Enabled: true, HeaderToken: "tok"}, true},
		{"token with default username", AuthConfig{Enabled: true, Username: "admin", HeaderToken: "tok"}, true},
		{"nothing set", AuthConfig{Enabled: true, Username: "admin"}, false},
		{"password without username", AuthConfig{Enabled: true, Password: "pw"}, false},
		{"example password", AuthConfig{Enabled: true, Username: "admin", Password: "change-me"}, false},
		{"example password with token", AuthConfig{Enabled: true, Username: "admin", Password: "change-me", HeaderToken: "tok"}, false},
	}
	for _, c := range cases {
		err := Config{Auth: c.auth}.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestValidateOIDC(t *testing.T) {
	good := OIDCConfig{Issuer: "https://auth.example.com", ClientID: "dash", RedirectURL: "https://dns.example.com/dns/auth/callback", AllowedGroups: []string{"admins"}}
	cases := []struct {
		name string
		mod  func(*OIDCConfig)
		ok   bool
	}{
		{"valid", func(*OIDCConfig) {}, true},
		{"http issuer", func(o *OIDCConfig) { o.Issuer = "http://auth.example.com" }, false},
		{"http localhost issuer", func(o *OIDCConfig) { o.Issuer = "http://127.0.0.1:5556" }, true},
		{"no client id", func(o *OIDCConfig) { o.ClientID = "" }, false},
		{"relative redirect", func(o *OIDCConfig) { o.RedirectURL = "/dns/auth/callback" }, false},
		{"redirect outside base path", func(o *OIDCConfig) { o.RedirectURL = "https://dns.example.com/auth/callback" }, false},
		{"no allow rule", func(o *OIDCConfig) { o.AllowedGroups = nil }, false},
		{"allow all", func(o *OIDCConfig) { o.AllowedGroups = nil; o.AllowAllUsers = true }, true},
		{"short session secret", func(o *OIDCConfig) { o.SessionSecret = "short" }, false},
		{"negative hours", func(o *OIDCConfig) { o.SessionHours = -1 }, false},
	}
	for _, c := range cases {
		o := good
		c.mod(&o)
		err := Config{UI: UIConfig{BasePath: "/dns/"}, Auth: AuthConfig{Enabled: true, OIDC: o}}.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", c.name, err, c.ok)
		}
	}
	// OIDC alone is a valid auth method.
	if err := (Config{Auth: AuthConfig{Enabled: true, OIDC: OIDCConfig{Issuer: "https://a.example", ClientID: "x", RedirectURL: "https://d.example/auth/callback", AllowAllUsers: true}}}).Validate(); err != nil {
		t.Errorf("OIDC-only auth rejected: %v", err)
	}
}
