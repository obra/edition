// Package config loads Edition's runtime configuration from environment
// variables. Unset or empty variables fall back to the documented defaults.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Config holds Edition's runtime configuration.
type Config struct {
	DatabasePath         string
	Addr                 string
	Password             string
	PasswordHash         string
	SessionSecret        string
	APIToken             string
	AuthDisabled         bool
	PublicURL            string
	RPID                 string
	RPOrigins            []string
	OIDC                 OIDCConfig
	LunaRouteBaseURL     string
	LunaRouteAPIKey      string
	EmbedModel           string
	DeciderModel         string
	LLMModel             string
	AllowPrivateFeeds    bool
	PollerWorkers        int
	ClusterWindowDays    int
	StorySimThreshold    float32
	StoryDecideThreshold float64
	TopicDecideThreshold float64
	DimThreshold         float64
	EmbedBackfill        bool
	Timezone             string
}

const (
	defaultDatabasePath     = "edition.db"
	defaultAddr             = ":8080"
	defaultLunaRouteBaseURL = "https://gw.lunaroute.com/v1"
	defaultEmbedModel       = "emb-qwen3"
	defaultDeciderModel     = "pplx-decider-v1.3"
	defaultLLMModel         = "deepseek-4.1-flash-background"
	defaultTimezone         = "UTC"
)

// OIDCConfig configures optional OpenID Connect sign-in. It is enabled when
// Issuer is set.
type OIDCConfig struct {
	Issuer        string
	ClientID      string
	ClientSecret  string
	RedirectURL   string
	Scopes        []string
	UsernameClaim string
	AllowedUsers  []string
	ProviderName  string
	Only          bool
}

// Enabled reports whether OIDC sign-in is configured.
func (c OIDCConfig) Enabled() bool { return c.Issuer != "" }

const (
	oidcCallbackPath         = "/api/auth/oidc/callback"
	defaultOIDCUsernameClaim = "preferred_username"
	defaultOIDCProviderName  = "SSO"
)

var defaultOIDCScopes = []string{"openid", "profile", "email"}

// loadOIDC reads and validates the EDITION_OIDC_* variables. publicURL fills
// in the redirect URL when EDITION_OIDC_REDIRECT_URL is unset.
func loadOIDC(publicURL string) (OIDCConfig, error) {
	cfg := OIDCConfig{
		Issuer:        strings.TrimRight(os.Getenv("EDITION_OIDC_ISSUER"), "/"),
		ClientID:      os.Getenv("EDITION_OIDC_CLIENT_ID"),
		ClientSecret:  os.Getenv("EDITION_OIDC_CLIENT_SECRET"),
		RedirectURL:   os.Getenv("EDITION_OIDC_REDIRECT_URL"),
		Scopes:        stringListEnv("EDITION_OIDC_SCOPES"),
		UsernameClaim: stringEnv("EDITION_OIDC_USERNAME_CLAIM", defaultOIDCUsernameClaim),
		AllowedUsers:  stringListEnv("EDITION_OIDC_ALLOWED_USERS"),
		ProviderName:  stringEnv("EDITION_OIDC_PROVIDER_NAME", defaultOIDCProviderName),
	}
	var err error
	if cfg.Only, err = boolEnv("EDITION_OIDC_ONLY", false); err != nil {
		return OIDCConfig{}, err
	}
	if !cfg.Enabled() {
		if cfg.Only {
			return OIDCConfig{}, fmt.Errorf("EDITION_OIDC_ONLY requires EDITION_OIDC_ISSUER")
		}
		return OIDCConfig{}, nil
	}
	if cfg.ClientID == "" {
		return OIDCConfig{}, fmt.Errorf("EDITION_OIDC_CLIENT_ID is required when EDITION_OIDC_ISSUER is set")
	}
	if len(cfg.AllowedUsers) == 0 {
		return OIDCConfig{}, fmt.Errorf("EDITION_OIDC_ALLOWED_USERS is required when EDITION_OIDC_ISSUER is set")
	}
	if cfg.RedirectURL == "" {
		if publicURL == "" {
			return OIDCConfig{}, fmt.Errorf("EDITION_OIDC_REDIRECT_URL or EDITION_PUBLIC_URL is required when EDITION_OIDC_ISSUER is set")
		}
		cfg.RedirectURL = publicURL + oidcCallbackPath
	}
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = append([]string(nil), defaultOIDCScopes...)
	}
	return cfg, nil
}

// Load reads the configuration from the environment.
func Load() (Config, error) {
	cfg := Config{
		DatabasePath:     stringEnv("EDITION_DB_PATH", defaultDatabasePath),
		Addr:             stringEnv("EDITION_ADDR", defaultAddr),
		Password:         os.Getenv("EDITION_PASSWORD"),
		PasswordHash:     os.Getenv("EDITION_PASSWORD_HASH"),
		SessionSecret:    os.Getenv("EDITION_SESSION_SECRET"),
		APIToken:         os.Getenv("EDITION_API_TOKEN"),
		PublicURL:        strings.TrimRight(os.Getenv("EDITION_PUBLIC_URL"), "/"),
		RPID:             os.Getenv("EDITION_RP_ID"),
		RPOrigins:        stringListEnv("EDITION_RP_ORIGINS"),
		LunaRouteBaseURL: stringEnv("LUNAROUTE_BASE_URL", defaultLunaRouteBaseURL),
		LunaRouteAPIKey:  os.Getenv("LUNAROUTE_API_KEY"),
		EmbedModel:       stringEnv("EDITION_EMBED_MODEL", defaultEmbedModel),
		DeciderModel:     stringEnv("EDITION_DECIDER_MODEL", defaultDeciderModel),
		LLMModel:         stringEnv("EDITION_LLM_MODEL", defaultLLMModel),
		Timezone:         stringEnv("EDITION_TIMEZONE", defaultTimezone),
	}

	var err error
	if cfg.AuthDisabled, err = boolEnv("EDITION_AUTH_DISABLED", false); err != nil {
		return Config{}, err
	}
	if cfg.AllowPrivateFeeds, err = boolEnv("EDITION_ALLOW_PRIVATE_FEEDS", false); err != nil {
		return Config{}, err
	}
	if cfg.PollerWorkers, err = intEnv("EDITION_POLLER_WORKERS", 8); err != nil {
		return Config{}, err
	}
	if cfg.ClusterWindowDays, err = intEnv("EDITION_CLUSTER_WINDOW_DAYS", 30); err != nil {
		return Config{}, err
	}
	if cfg.StorySimThreshold, err = float32Env("EDITION_STORY_SIM_THRESHOLD", 0.72); err != nil {
		return Config{}, err
	}
	if cfg.StoryDecideThreshold, err = float64Env("EDITION_STORY_DECIDE_THRESHOLD", 0.70); err != nil {
		return Config{}, err
	}
	if cfg.TopicDecideThreshold, err = float64Env("EDITION_TOPIC_DECIDE_THRESHOLD", 0.65); err != nil {
		return Config{}, err
	}
	if cfg.DimThreshold, err = float64Env("EDITION_DIM_THRESHOLD", -0.35); err != nil {
		return Config{}, err
	}
	if cfg.EmbedBackfill, err = boolEnv("EDITION_EMBED_BACKFILL", true); err != nil {
		return Config{}, err
	}
	if cfg.OIDC, err = loadOIDC(cfg.PublicURL); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func stringEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

// stringListEnv splits a comma-separated environment variable into trimmed,
// non-empty values. An unset or blank variable yields a nil slice.
func stringListEnv(key string) []string {
	raw := os.Getenv(key)
	if raw == "" {
		return nil
	}
	var values []string
	for _, part := range strings.Split(raw, ",") {
		if value := strings.TrimSpace(part); value != "" {
			values = append(values, value)
		}
	}
	return values
}

func boolEnv(key string, fallback bool) (bool, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}

func intEnv(key string, fallback int) (int, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}

func float32Env(key string, fallback float32) (float32, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(raw, 32)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return float32(value), nil
}

func float64Env(key string, fallback float64) (float64, error) {
	raw := os.Getenv(key)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}
