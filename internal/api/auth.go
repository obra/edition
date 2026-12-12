// Package api provides Edition's HTTP JSON API building blocks: route-scoped
// single-user authentication, JSON response helpers, and the embedded
// single-page app handler.
package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	// SessionCookieName is the cookie that carries a signed session token.
	SessionCookieName = "edition_session"

	// SessionMaxAge is how long a signed session remains valid.
	SessionMaxAge = 30 * 24 * time.Hour

	sessionSecretLength = 32
	maxLoginBodyBytes   = 1 << 20
)

// SessionClaims holds the authenticated browser session embedded in the HMAC
// cookie.
type SessionClaims struct {
	UserID         int64  `json:"uid"`
	Username       string `json:"u,omitempty"`
	AuthMethod     string `json:"m"`
	SessionVersion int    `json:"v"`
	ExpiresAt      int64  `json:"exp"`
}

// AuthUser is the minimal user record AuthManager needs for sessions and login.
type AuthUser struct {
	ID             int64
	Username       string
	SessionVersion int
	PasskeyCount   int
}

// AuthStore backs AuthManager with SQLite users and passkey counts.
type AuthStore interface {
	UserCount(ctx context.Context) (int, error)
	PasskeyCount(ctx context.Context) (int, error)
	GetUserByID(ctx context.Context, id int64) (*AuthUser, error)
	AuthenticatePassword(ctx context.Context, username, password string) (*AuthUser, error)
}

// AuthStatusResponse is the JSON body returned by GET /api/auth/status and
// login/setup.
type AuthStatusResponse struct {
	AuthEnabled     bool   `json:"auth_enabled"`
	SetupRequired   bool   `json:"setup_required"`
	Authenticated   bool   `json:"authenticated"`
	AuthMethod      string `json:"auth_method,omitempty"`
	Username        string `json:"username,omitempty"`
	PasskeyCount    int    `json:"passkey_count"`
	PasskeysEnabled bool   `json:"passkeys_enabled"`
	OIDCEnabled     bool   `json:"oidc_enabled"`
	OIDCOnly        bool   `json:"oidc_only"`
	OIDCProvider    string `json:"oidc_provider_name,omitempty"`
}

// AuthManager enforces Edition's optional authentication. When no auth store
// and no password or password hash are configured, every request counts as
// authenticated.
type AuthManager struct {
	password      string
	passwordHash  string
	secret        []byte
	apiToken      string
	tokenVerifier TokenVerifier
	authStore     AuthStore
	authDisabled  bool
	passkeys      func(*http.Request) bool
	loginLimiter  *RateLimiter
	forceSecure   bool
	oidcEnabled   bool
	oidcOnly      bool
	oidcProvider  string
}

// TokenVerifier checks a plaintext Bearer token against stored credentials.
type TokenVerifier interface {
	VerifyToken(ctx context.Context, plaintext string) (bool, error)
}

// NewAuthManager builds an AuthManager from the configured credentials.
//
// A non-empty passwordHash must be a valid bcrypt hash and takes precedence
// over the plaintext password when both are set. When sessionSecret is empty, a
// random 32-byte HMAC key is generated; otherwise the raw bytes of the supplied
// string are used.
func NewAuthManager(password, passwordHash, sessionSecret string) (*AuthManager, error) {
	if passwordHash != "" {
		if _, err := bcrypt.Cost([]byte(passwordHash)); err != nil {
			return nil, fmt.Errorf("invalid password hash: %w", err)
		}
	}

	secret := []byte(sessionSecret)
	if sessionSecret == "" {
		secret = make([]byte, sessionSecretLength)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("generate session secret: %w", err)
		}
	}

	return &AuthManager{
		password:     password,
		passwordHash: passwordHash,
		secret:       secret,
	}, nil
}

// authMode is the resolved authentication mode for one request.
type authMode struct {
	dbUserMode    bool
	setupRequired bool
}

// mode resolves the four-state auth precedence using the store's user count.
func (a *AuthManager) mode(ctx context.Context) (authMode, error) {
	if a.authDisabled {
		return authMode{}, nil
	}
	if a.authStore == nil {
		return authMode{}, nil
	}
	users, err := a.authStore.UserCount(ctx)
	if err != nil {
		return authMode{}, err
	}
	if users > 0 {
		return authMode{dbUserMode: true}, nil
	}
	// With OIDC configured, the first allowed OIDC sign-in creates the owner,
	// so first-run password onboarding is skipped.
	return authMode{setupRequired: a.password == "" && a.passwordHash == "" && !a.oidcEnabled}, nil
}

// Enabled reports whether authentication is enforced.
func (a *AuthManager) Enabled() bool {
	if a.authDisabled {
		return false
	}
	if a.authStore != nil {
		return true
	}
	return a.password != "" || a.passwordHash != ""
}

// SetupRequired reports whether first-run onboarding still needs to create the
// owner user.
func (a *AuthManager) SetupRequired(ctx context.Context) (bool, error) {
	mode, err := a.mode(ctx)
	if err != nil {
		return false, err
	}
	return mode.setupRequired, nil
}

// WithAPIToken configures a static Bearer token accepted on every request.
func (a *AuthManager) WithAPIToken(token string) *AuthManager {
	a.apiToken = token
	return a
}

// WithTokenVerifier configures a verifier for hashed Bearer tokens stored in
// the database.
func (a *AuthManager) WithTokenVerifier(verifier TokenVerifier) *AuthManager {
	a.tokenVerifier = verifier
	return a
}

// WithAuthStore wires SQLite-backed users and passkeys into AuthManager.
func (a *AuthManager) WithAuthStore(store AuthStore) *AuthManager {
	a.authStore = store
	return a
}

// WithAuthDisabled explicitly opts out of authentication.
func (a *AuthManager) WithAuthDisabled(disabled bool) *AuthManager {
	a.authDisabled = disabled
	return a
}

// WithPasskeysEnabled overrides the WebAuthn availability reported in status
// responses.
func (a *AuthManager) WithPasskeysEnabled(enabled func(*http.Request) bool) *AuthManager {
	a.passkeys = enabled
	return a
}

// WithLoginRateLimiter throttles password login attempts per client IP.
func (a *AuthManager) WithLoginRateLimiter(limiter *RateLimiter) *AuthManager {
	a.loginLimiter = limiter
	return a
}

// WithSecureCookies forces the Secure flag on session cookies even when a
// request arrives over plain HTTP, for deployments whose configured public
// URL is HTTPS behind a TLS terminator.
func (a *AuthManager) WithSecureCookies(force bool) *AuthManager {
	a.forceSecure = force
	return a
}

// WithOIDC records that OIDC sign-in is configured. When only is true,
// password and passkey sign-in are refused.
func (a *AuthManager) WithOIDC(enabled, only bool, providerName string) *AuthManager {
	a.oidcEnabled = enabled
	a.oidcOnly = enabled && only
	a.oidcProvider = providerName
	return a
}

// OIDCOnly reports whether OIDC is the only accepted browser sign-in.
func (a *AuthManager) OIDCOnly() bool { return a.oidcOnly }

// withOIDCStatus adds the OIDC sign-in options to a status body.
func (a *AuthManager) withOIDCStatus(status AuthStatusResponse) AuthStatusResponse {
	if a.oidcEnabled && a.Enabled() {
		status.OIDCEnabled = true
		status.OIDCOnly = a.oidcOnly
		status.OIDCProvider = a.oidcProvider
		if a.oidcOnly {
			status.PasskeysEnabled = false
		}
	}
	return status
}

// Authenticated reports whether the request carries a valid Bearer token or
// session cookie. It always returns true when authentication is disabled.
func (a *AuthManager) Authenticated(r *http.Request) bool {
	if !a.Enabled() {
		return true
	}
	if token, present := bearerToken(r.Header.Get("Authorization")); present {
		return a.validBearerToken(r, token)
	}
	_, ok := a.SessionFromRequest(r)
	return ok
}

// validBearerToken checks plaintext against the static token and verifier.
func (a *AuthManager) validBearerToken(r *http.Request, plaintext string) bool {
	if a.apiToken != "" && subtle.ConstantTimeCompare([]byte(plaintext), []byte(a.apiToken)) == 1 {
		return true
	}
	if a.tokenVerifier != nil {
		ok, err := a.tokenVerifier.VerifyToken(r.Context(), plaintext)
		return err == nil && ok
	}
	return false
}

// bearerToken extracts the token from an Authorization header with a
// case-insensitive "Bearer " prefix. The second result reports whether the
// header used the Bearer scheme at all, even when the token is empty. A bare
// "Bearer" scheme with no trailing space is a malformed Bearer credential, not
// a reason to fall back to the session cookie.
func bearerToken(header string) (string, bool) {
	if strings.EqualFold(strings.TrimSpace(header), "Bearer") {
		return "", true
	}
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(header[len(prefix):]), true
}

// RequireAuth wraps next, accepting either a valid Bearer token or a browser
// session cookie. A present but invalid Bearer header is always rejected
// without falling back to the cookie.
func (a *AuthManager) RequireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Enabled() {
			next.ServeHTTP(w, r)
			return
		}
		if token, present := bearerToken(r.Header.Get("Authorization")); present {
			if a.validBearerToken(r, token) {
				next.ServeHTTP(w, r)
				return
			}
			WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		claims, ok := a.SessionFromRequest(r)
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(withSessionClaims(r.Context(), claims)))
	})
}

// RequireSession wraps next, accepting only a browser session cookie when auth
// is enabled. Bearer tokens are forbidden so they can never reach privileged
// account and credential endpoints.
func (a *AuthManager) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Enabled() {
			next.ServeHTTP(w, r)
			return
		}
		if _, present := bearerToken(r.Header.Get("Authorization")); present {
			WriteError(w, http.StatusForbidden, "browser session required")
			return
		}
		claims, ok := a.SessionFromRequest(r)
		if !ok {
			WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r.WithContext(withSessionClaims(r.Context(), claims)))
	})
}

// sessionContextKey scopes session claims stored on a request context.
type sessionContextKey struct{}

// withSessionClaims stores claims on ctx for SessionFromContext.
func withSessionClaims(ctx context.Context, claims *SessionClaims) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, claims)
}

// SessionFromContext returns the browser session claims attached by
// RequireAuth or RequireSession.
func SessionFromContext(ctx context.Context) (*SessionClaims, bool) {
	claims, ok := ctx.Value(sessionContextKey{}).(*SessionClaims)
	return claims, ok
}

// IssueSessionCookie signs claims into the session cookie. A zero ExpiresAt
// defaults to now plus SessionMaxAge.
func (a *AuthManager) IssueSessionCookie(w http.ResponseWriter, r *http.Request, claims SessionClaims) {
	if claims.ExpiresAt == 0 {
		claims.ExpiresAt = time.Now().Add(SessionMaxAge).Unix()
	}
	payload, _ := json.Marshal(claims)
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	a.setSessionCookie(w, r, encoded+"."+a.sign(encoded), int(SessionMaxAge.Seconds()), time.Time{})
}

// ClearSessionCookie expires the session cookie.
func (a *AuthManager) ClearSessionCookie(w http.ResponseWriter, r *http.Request) {
	a.setSessionCookie(w, r, "", -1, time.Unix(0, 0))
}

// setSessionCookie writes the edition_session cookie with the shared security
// attributes.
func (a *AuthManager) setSessionCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int, expires time.Time) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   a.secureCookie(r),
	})
}

// SessionFromRequest verifies the session cookie's signature and expiry, and
// when it names a database user checks that the user still exists with the
// claimed session version.
func (a *AuthManager) SessionFromRequest(r *http.Request) (*SessionClaims, bool) {
	cookie, err := r.Cookie(SessionCookieName)
	if err != nil {
		return nil, false
	}
	encoded, signature, ok := strings.Cut(cookie.Value, ".")
	if !ok || encoded == "" {
		return nil, false
	}
	if !hmac.Equal([]byte(a.sign(encoded)), []byte(signature)) {
		return nil, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	var claims SessionClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, false
	}
	if time.Now().Unix() >= claims.ExpiresAt {
		return nil, false
	}
	if claims.UserID > 0 && a.authStore != nil {
		user, err := a.authStore.GetUserByID(r.Context(), claims.UserID)
		if err != nil || user == nil || user.SessionVersion != claims.SessionVersion {
			return nil, false
		}
	}
	return &claims, true
}

// StatusHandler reports the resolved auth mode and the current request's
// authentication state.
func (a *AuthManager) StatusHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		status, err := a.status(r)
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "internal server error")
			return
		}
		WriteJSON(w, http.StatusOK, status)
	}
}

// LoggedOutStatus builds the auth status body shared by signed-out responses.
// It reports enrolled passkeys so the login screen can offer passkey sign-in
// before any user authenticates.
func (a *AuthManager) LoggedOutStatus(r *http.Request) (AuthStatusResponse, error) {
	mode, err := a.mode(r.Context())
	if err != nil {
		return AuthStatusResponse{}, err
	}
	status := AuthStatusResponse{
		AuthEnabled:   a.Enabled(),
		SetupRequired: mode.setupRequired,
	}
	if a.passkeys != nil && (mode.dbUserMode || mode.setupRequired) {
		status.PasskeysEnabled = a.passkeys(r)
	}
	if mode.dbUserMode && a.authStore != nil {
		if count, err := a.authStore.PasskeyCount(r.Context()); err == nil {
			status.PasskeyCount = count
		}
	}
	return a.withOIDCStatus(status), nil
}

// status builds the full auth status body for a request.
func (a *AuthManager) status(r *http.Request) (AuthStatusResponse, error) {
	status, err := a.LoggedOutStatus(r)
	if err != nil {
		return AuthStatusResponse{}, err
	}
	if !a.Enabled() {
		status.Authenticated = true
		return status, nil
	}
	if token, present := bearerToken(r.Header.Get("Authorization")); present {
		status.Authenticated = a.validBearerToken(r, token)
		return status, nil
	}
	claims, ok := a.SessionFromRequest(r)
	if !ok {
		return status, nil
	}
	status.Authenticated = true
	status.AuthMethod = claims.AuthMethod
	status.Username = claims.Username
	if claims.UserID > 0 && a.authStore != nil {
		status.PasskeyCount = 0
		if user, err := a.authStore.GetUserByID(r.Context(), claims.UserID); err == nil && user != nil {
			status.Username = user.Username
			status.PasskeyCount = user.PasskeyCount
		}
	}
	return status, nil
}

// LoginHandler checks the JSON credentials body and, on success, sets the
// session cookie. When authentication is disabled it succeeds without a
// cookie. First-run onboarding answers 409 until setup creates the owner user.
func (a *AuthManager) LoginHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !a.Enabled() {
			WriteJSON(w, http.StatusOK, AuthStatusResponse{Authenticated: true})
			return
		}
		if a.oidcOnly {
			WriteError(w, http.StatusForbidden, "password sign-in is disabled")
			return
		}
		mode, err := a.mode(r.Context())
		if err != nil {
			WriteError(w, http.StatusInternalServerError, "internal server error")
			return
		}

		if a.loginLimiter != nil {
			allowed, retryAfter := a.loginLimiter.Allow(ClientIP(r))
			if !allowed {
				WriteRateLimited(w, retryAfter)
				return
			}
		}

		r.Body = http.MaxBytesReader(w, r.Body, maxLoginBodyBytes)
		var request struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			WriteError(w, http.StatusBadRequest, "invalid request")
			return
		}
		// No user and no configured password: nothing can match. This is the
		// OIDC bootstrap state, where the first OIDC sign-in creates the owner.
		if mode.setupRequired || (!mode.dbUserMode && a.password == "" && a.passwordHash == "") {
			WriteError(w, http.StatusConflict, "setup required")
			return
		}

		status := AuthStatusResponse{AuthEnabled: true}
		claims := SessionClaims{AuthMethod: "password"}
		if mode.dbUserMode {
			user, err := a.authStore.AuthenticatePassword(r.Context(), request.Username, request.Password)
			if err != nil || user == nil {
				WriteError(w, http.StatusUnauthorized, "invalid credentials")
				return
			}
			claims.UserID = user.ID
			claims.Username = user.Username
			claims.SessionVersion = user.SessionVersion
			status.Username = user.Username
			status.PasskeyCount = user.PasskeyCount
			if a.passkeys != nil {
				status.PasskeysEnabled = a.passkeys(r)
			}
		} else if !a.checkPassword(request.Password) {
			WriteError(w, http.StatusUnauthorized, "invalid password")
			return
		}

		a.IssueSessionCookie(w, r, claims)
		status.Authenticated = true
		status.AuthMethod = "password"
		WriteJSON(w, http.StatusOK, a.withOIDCStatus(status))
	}
}

// LogoutHandler clears the session cookie and reports the logged-out status.
func (a *AuthManager) LogoutHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		a.ClearSessionCookie(w, r)
		status, err := a.LoggedOutStatus(r)
		if err != nil {
			status = AuthStatusResponse{AuthEnabled: a.Enabled(), Authenticated: false}
		}
		WriteJSON(w, http.StatusOK, status)
	}
}

// secureCookie reports whether the session cookie must carry the Secure flag.
// TLS requests are secure, and reverse proxies report HTTPS through
// X-Forwarded-Proto.
func (a *AuthManager) secureCookie(r *http.Request) bool {
	return a.forceSecure || r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// checkPassword verifies candidate against the configured credentials. A
// bcrypt hash wins over a plaintext password when both are set.
func (a *AuthManager) checkPassword(candidate string) bool {
	if a.passwordHash != "" {
		return bcrypt.CompareHashAndPassword([]byte(a.passwordHash), []byte(candidate)) == nil
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.password)) == 1
}

// sign returns the lowercase hex HMAC-SHA256 of message.
func (a *AuthManager) sign(message string) string {
	mac := hmac.New(sha256.New, a.secret)
	_, _ = mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}
