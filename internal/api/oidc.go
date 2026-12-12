package api

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/obra/edition/internal/service"
)

const (
	// OIDCStateCookieName carries the signed state, nonce, and PKCE verifier
	// between the login redirect and the callback.
	OIDCStateCookieName = "edition_oidc"

	oidcCookiePath     = "/api/auth/oidc/"
	oidcStateMaxAge    = 10 * time.Minute
	oidcDiscoveryLimit = 10 * time.Second
)

// OIDCSettings is the provider configuration OIDCLogin needs.
type OIDCSettings struct {
	Issuer        string
	ClientID      string
	ClientSecret  string
	RedirectURL   string
	Scopes        []string
	UsernameClaim string
	AllowedUsers  []string
}

// OIDCOwnerResolver maps a verified, allowlisted identity to a local user.
type OIDCOwnerResolver interface {
	ResolveOIDCOwner(ctx context.Context, identity string) (*service.AuthUserRef, error)
}

// OIDCLogin serves the authorization-code + PKCE sign-in flow. Discovery is
// lazy and retried until it succeeds, so Edition still boots while the
// identity provider is unreachable.
type OIDCLogin struct {
	settings   OIDCSettings
	auth       *AuthManager
	resolver   OIDCOwnerResolver
	limiter    *RateLimiter
	httpClient *http.Client

	mu       sync.Mutex
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

// NewOIDCLogin builds the OIDC sign-in handlers. httpClient may be nil.
func NewOIDCLogin(settings OIDCSettings, auth *AuthManager, resolver OIDCOwnerResolver, limiter *RateLimiter, httpClient *http.Client) *OIDCLogin {
	return &OIDCLogin{settings: settings, auth: auth, resolver: resolver, limiter: limiter, httpClient: httpClient}
}

// oidcState is the payload of the signed state cookie.
type oidcState struct {
	State     string `json:"s"`
	Nonce     string `json:"n"`
	Verifier  string `json:"v"`
	ExpiresAt int64  `json:"exp"`
}

func (o *OIDCLogin) context(ctx context.Context) context.Context {
	if o.httpClient != nil {
		return oidc.ClientContext(ctx, o.httpClient)
	}
	return ctx
}

// discover returns the cached provider, running discovery on first use.
func (o *OIDCLogin) discover(ctx context.Context) (*oidc.Provider, *oidc.IDTokenVerifier, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider != nil {
		return o.provider, o.verifier, nil
	}
	ctx, cancel := context.WithTimeout(o.context(ctx), oidcDiscoveryLimit)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, o.settings.Issuer)
	if err != nil {
		return nil, nil, fmt.Errorf("oidc discovery: %w", err)
	}
	o.provider = provider
	o.verifier = provider.Verifier(&oidc.Config{ClientID: o.settings.ClientID})
	return o.provider, o.verifier, nil
}

func (o *OIDCLogin) oauthConfig(provider *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     o.settings.ClientID,
		ClientSecret: o.settings.ClientSecret,
		RedirectURL:  o.settings.RedirectURL,
		Endpoint:     provider.Endpoint(),
		Scopes:       o.settings.Scopes,
	}
}

// LoginHandler starts the flow: it stores state, nonce, and a PKCE verifier
// in a signed cookie and redirects the browser to the provider.
func (o *OIDCLogin) LoginHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !o.auth.Enabled() {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
		provider, _, err := o.discover(r.Context())
		if err != nil {
			slog.Error("oidc login", "err", err)
			oidcFail(w, http.StatusBadGateway, "The identity provider is unreachable. Try again shortly.")
			return
		}
		state := oidcState{
			State:     randomToken(),
			Nonce:     randomToken(),
			Verifier:  oauth2.GenerateVerifier(),
			ExpiresAt: time.Now().Add(oidcStateMaxAge).Unix(),
		}
		payload, _ := json.Marshal(state)
		encoded := base64.RawURLEncoding.EncodeToString(payload)
		o.setStateCookie(w, r, encoded+"."+o.auth.sign("oidc:"+encoded), int(oidcStateMaxAge.Seconds()))

		target := o.oauthConfig(provider).AuthCodeURL(state.State,
			oidc.Nonce(state.Nonce), oauth2.S256ChallengeOption(state.Verifier))
		http.Redirect(w, r, target, http.StatusFound)
	}
}

// CallbackHandler finishes the flow: it checks state, exchanges the code with
// the PKCE verifier, verifies the ID token and nonce, enforces the allowlist,
// and issues Edition's normal session cookie.
func (o *OIDCLogin) CallbackHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if o.limiter != nil {
			if allowed, retryAfter := o.limiter.Allow(ClientIP(r)); !allowed {
				WriteRateLimited(w, retryAfter)
				return
			}
		}
		state, ok := o.readStateCookie(r)
		o.setStateCookie(w, r, "", -1)
		if !ok {
			oidcFail(w, http.StatusBadRequest, "Sign-in expired or was started in another browser. Please try again.")
			return
		}
		query := r.URL.Query()
		if providerErr := query.Get("error"); providerErr != "" {
			slog.Warn("oidc provider error", "error", providerErr, "description", query.Get("error_description"))
			oidcFail(w, http.StatusUnauthorized, "The identity provider refused the sign-in: "+providerErr)
			return
		}
		if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(state.State)) != 1 {
			oidcFail(w, http.StatusBadRequest, "Sign-in state did not match. Please try again.")
			return
		}
		code := query.Get("code")
		if code == "" {
			oidcFail(w, http.StatusBadRequest, "The identity provider returned no authorization code.")
			return
		}

		provider, verifier, err := o.discover(r.Context())
		if err != nil {
			slog.Error("oidc callback", "err", err)
			oidcFail(w, http.StatusBadGateway, "The identity provider is unreachable. Try again shortly.")
			return
		}
		ctx := o.context(r.Context())
		token, err := o.oauthConfig(provider).Exchange(ctx, code, oauth2.VerifierOption(state.Verifier))
		if err != nil {
			slog.Warn("oidc code exchange", "err", err)
			oidcFail(w, http.StatusUnauthorized, "Could not complete sign-in with the identity provider.")
			return
		}
		rawIDToken, _ := token.Extra("id_token").(string)
		if rawIDToken == "" {
			oidcFail(w, http.StatusUnauthorized, "The identity provider returned no ID token.")
			return
		}
		idToken, err := verifier.Verify(ctx, rawIDToken)
		if err != nil {
			slog.Warn("oidc id token", "err", err)
			oidcFail(w, http.StatusUnauthorized, "The identity provider's ID token was not valid.")
			return
		}
		if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(state.Nonce)) != 1 {
			oidcFail(w, http.StatusUnauthorized, "The identity provider's ID token was not valid.")
			return
		}

		identity, err := o.identity(ctx, provider, idToken, token)
		if err != nil {
			slog.Warn("oidc identity", "err", err)
			oidcFail(w, http.StatusUnauthorized, "The identity provider did not say who you are.")
			return
		}
		if !o.allowed(identity) {
			slog.Warn("oidc identity not allowed", "identity", identity)
			oidcFail(w, http.StatusForbidden, "This account is not allowed to use this Edition.")
			return
		}
		user, err := o.resolver.ResolveOIDCOwner(r.Context(), identity)
		if errors.Is(err, service.ErrUnauthorized) {
			oidcFail(w, http.StatusForbidden, "No Edition account matches this identity.")
			return
		}
		if err != nil {
			slog.Error("oidc resolve owner", "err", err)
			oidcFail(w, http.StatusInternalServerError, "Sign-in failed.")
			return
		}
		o.auth.IssueSessionCookie(w, r, SessionClaims{
			UserID: user.ID, Username: user.Username, AuthMethod: "oidc", SessionVersion: user.SessionVersion,
		})
		http.Redirect(w, r, "/", http.StatusFound)
	}
}

// identity reads the configured username claim from the ID token, falling
// back to the UserInfo endpoint when the token omits it.
func (o *OIDCLogin) identity(ctx context.Context, provider *oidc.Provider, idToken *oidc.IDToken, token *oauth2.Token) (string, error) {
	var claims map[string]any
	if err := idToken.Claims(&claims); err != nil {
		return "", err
	}
	if value, ok := claims[o.settings.UsernameClaim].(string); ok && value != "" {
		return value, nil
	}
	info, err := provider.UserInfo(ctx, oauth2.StaticTokenSource(token))
	if err != nil {
		return "", fmt.Errorf("userinfo: %w", err)
	}
	claims = nil
	if err := info.Claims(&claims); err != nil {
		return "", err
	}
	if value, ok := claims[o.settings.UsernameClaim].(string); ok && value != "" {
		return value, nil
	}
	return "", fmt.Errorf("claim %q missing from id token and userinfo", o.settings.UsernameClaim)
}

func (o *OIDCLogin) allowed(identity string) bool {
	for _, candidate := range o.settings.AllowedUsers {
		if strings.EqualFold(candidate, identity) {
			return true
		}
	}
	return false
}

func (o *OIDCLogin) setStateCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     OIDCStateCookieName,
		Value:    value,
		Path:     oidcCookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   o.auth.secureCookie(r),
	})
}

func (o *OIDCLogin) readStateCookie(r *http.Request) (oidcState, bool) {
	cookie, err := r.Cookie(OIDCStateCookieName)
	if err != nil {
		return oidcState{}, false
	}
	encoded, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok || encoded == "" || subtle.ConstantTimeCompare([]byte(o.auth.sign("oidc:"+encoded)), []byte(signature)) != 1 {
		return oidcState{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return oidcState{}, false
	}
	var state oidcState
	if err := json.Unmarshal(payload, &state); err != nil || time.Now().Unix() >= state.ExpiresAt {
		return oidcState{}, false
	}
	return state, true
}

// randomToken returns 32 random bytes, base64url-encoded.
func randomToken() string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// oidcFail renders a minimal page for a browser that arrived by redirect and
// cannot read a JSON error.
func oidcFail(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Sign-in failed</title><body style="font-family:system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem"><h1>Sign-in failed</h1><p>%s</p><p><a href="/">Back to Edition</a></p></body>`, html.EscapeString(message))
}
