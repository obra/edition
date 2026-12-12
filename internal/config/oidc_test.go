package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/obra/edition/internal/config"
)

func TestLoadOIDCDisabledByDefault(t *testing.T) {
	clearEnv(t)
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OIDC.Enabled() {
		t.Fatalf("OIDC enabled without EDITION_OIDC_ISSUER: %+v", cfg.OIDC)
	}
}

func TestLoadOIDCDefaults(t *testing.T) {
	clearEnv(t)
	t.Setenv("EDITION_PUBLIC_URL", "https://edition.example/")
	t.Setenv("EDITION_OIDC_ISSUER", "https://idm.example/oauth2/openid/edition/")
	t.Setenv("EDITION_OIDC_CLIENT_ID", "edition")
	t.Setenv("EDITION_OIDC_CLIENT_SECRET", "secret")
	t.Setenv("EDITION_OIDC_ALLOWED_USERS", "jesse@idm.example, other")

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	o := cfg.OIDC
	if !o.Enabled() || o.Only {
		t.Fatalf("Enabled=%v Only=%v", o.Enabled(), o.Only)
	}
	if want := "https://idm.example/oauth2/openid/edition"; o.Issuer != want {
		t.Errorf("Issuer = %q, want %q", o.Issuer, want)
	}
	if want := "https://edition.example/api/auth/oidc/callback"; o.RedirectURL != want {
		t.Errorf("RedirectURL = %q, want %q", o.RedirectURL, want)
	}
	if !slices.Equal(o.Scopes, []string{"openid", "profile", "email"}) {
		t.Errorf("Scopes = %v", o.Scopes)
	}
	if o.UsernameClaim != "preferred_username" || o.ProviderName != "SSO" {
		t.Errorf("UsernameClaim=%q ProviderName=%q", o.UsernameClaim, o.ProviderName)
	}
	if !slices.Equal(o.AllowedUsers, []string{"jesse@idm.example", "other"}) {
		t.Errorf("AllowedUsers = %v", o.AllowedUsers)
	}
}

func TestLoadOIDCValidation(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"only without issuer", map[string]string{"EDITION_OIDC_ONLY": "true"}, "EDITION_OIDC_ONLY"},
		{"missing client id", map[string]string{
			"EDITION_OIDC_ISSUER": "https://idm.example", "EDITION_OIDC_ALLOWED_USERS": "a", "EDITION_PUBLIC_URL": "https://e.example",
		}, "EDITION_OIDC_CLIENT_ID"},
		{"missing allowed users", map[string]string{
			"EDITION_OIDC_ISSUER": "https://idm.example", "EDITION_OIDC_CLIENT_ID": "c", "EDITION_PUBLIC_URL": "https://e.example",
		}, "EDITION_OIDC_ALLOWED_USERS"},
		{"missing redirect", map[string]string{
			"EDITION_OIDC_ISSUER": "https://idm.example", "EDITION_OIDC_CLIENT_ID": "c", "EDITION_OIDC_ALLOWED_USERS": "a",
		}, "EDITION_OIDC_REDIRECT_URL"},
		{"bad only", map[string]string{"EDITION_OIDC_ONLY": "maybe"}, "EDITION_OIDC_ONLY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := config.Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want mention of %s", err, tc.want)
			}
		})
	}
}
