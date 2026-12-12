package api_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	jose "github.com/go-jose/go-jose/v4"

	"github.com/obra/edition/internal/api"
	"github.com/obra/edition/internal/db"
	"github.com/obra/edition/internal/feeds"
	"github.com/obra/edition/internal/service"
)

// fakeIssuer is a minimal OIDC provider: discovery, JWKS, a token endpoint
// that enforces PKCE, and userinfo.
type fakeIssuer struct {
	t        *testing.T
	server   *httptest.Server
	key      *rsa.PrivateKey
	clientID string

	mu       sync.Mutex
	codes    map[string]fakeGrant
	username string // claim value issued for the next code
	omitName bool   // leave preferred_username out of the ID token
}

type fakeGrant struct {
	challenge string
	nonce     string
	username  string
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	f := &fakeIssuer{t: t, key: key, clientID: "edition", codes: map[string]fakeGrant{}, username: "jesse@idm.example"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		base := f.server.URL
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                base,
			"authorization_endpoint":                base + "/authorize",
			"token_endpoint":                        base + "/token",
			"userinfo_endpoint":                     base + "/userinfo",
			"jwks_uri":                              base + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /jwks", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	mux.HandleFunc("POST /token", f.token)
	mux.HandleFunc("GET /userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer access-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Lock()
		name := f.username
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "user-1", "preferred_username": name})
	})
	f.server = httptest.NewServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

// authorize plays the provider's consent step for an authorization URL and
// returns the code it would redirect back with.
func (f *fakeIssuer) authorize(authURL string) (code, state string) {
	f.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		f.t.Fatalf("parse authorize url: %v", err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		f.t.Fatalf("authorize url lacks S256 PKCE: %s", authURL)
	}
	if q.Get("client_id") != f.clientID || q.Get("nonce") == "" {
		f.t.Fatalf("authorize url missing client_id or nonce: %s", authURL)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	code = "code-" + q.Get("state")[:8]
	f.codes[code] = fakeGrant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), username: f.username}
	return code, q.Get("state")
}

func (f *fakeIssuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	grant, ok := f.codes[r.PostForm.Get("code")]
	delete(f.codes, r.PostForm.Get("code"))
	omit := f.omitName
	f.mu.Unlock()
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if !ok || base64.RawURLEncoding.EncodeToString(sum[:]) != grant.challenge {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	claims := map[string]any{
		"iss": f.server.URL, "aud": f.clientID, "sub": "user-1", "nonce": grant.nonce,
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	if !omit {
		claims["preferred_username"] = grant.username
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "access-token", "token_type": "Bearer", "expires_in": 3600, "id_token": f.sign(claims),
	})
}

func (f *fakeIssuer) sign(claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	if err != nil {
		f.t.Fatalf("signer: %v", err)
	}
	payload, _ := json.Marshal(claims)
	jws, err := signer.Sign(payload)
	if err != nil {
		f.t.Fatalf("sign: %v", err)
	}
	out, _ := jws.CompactSerialize()
	return out
}

type oidcTestServer struct {
	server      *httptest.Server
	issuer      *fakeIssuer
	authService *service.AuthService
	client      *http.Client
}

func newOIDCTestServer(t *testing.T, only bool) *oidcTestServer {
	t.Helper()
	issuer := newFakeIssuer(t)
	d := db.NewTestDB(t)
	authService := service.NewAuthService(d)
	tokens := service.NewTokenService(d)
	passkeys := service.NewPasskeyService(d, authService, "", "", nil)
	auth, err := api.NewAuthManager("", "", "oidc-test-secret")
	if err != nil {
		t.Fatalf("NewAuthManager: %v", err)
	}
	auth = auth.WithAuthStore(authTestStore{auth: authService}).
		WithTokenVerifier(tokens).
		WithOIDC(true, only, "Kanidm")

	srv := &oidcTestServer{issuer: issuer, authService: authService}
	mux := http.NewServeMux()
	srv.server = httptest.NewServer(mux)
	t.Cleanup(srv.server.Close)

	oidcLogin := api.NewOIDCLogin(api.OIDCSettings{
		Issuer:        issuer.server.URL,
		ClientID:      issuer.clientID,
		ClientSecret:  "client-secret",
		RedirectURL:   srv.server.URL + "/api/auth/oidc/callback",
		Scopes:        []string{"openid", "profile"},
		UsernameClaim: "preferred_username",
		AllowedUsers:  []string{"JESSE@idm.example"},
	}, auth, authService, nil, nil)

	stream := service.NewStreamService(d)
	mux.Handle("/", api.NewRouter(api.RouterDeps{
		Auth:        auth,
		AuthService: authService,
		Passkeys:    passkeys,
		Stream:      stream,
		Mutations:   service.NewMutationService(d, nil),
		Saved:       service.NewSavedService(d, feeds.NewSafeHTTPClient(2*time.Second, false), nil, stream, false),
		Feeds:       service.NewFeedService(d, nil, nil, nil),
		Topics:      service.NewTopicService(d, nil),
		Tokens:      tokens,
		OIDC:        oidcLogin,
		SPAFS:       fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte(apiTestIndexHTML)}},
	}))

	jar, _ := cookiejar.New(nil)
	srv.client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return srv
}

func (s *oidcTestServer) get(t *testing.T, path string) *http.Response {
	t.Helper()
	target := path
	if strings.HasPrefix(path, "/") {
		target = s.server.URL + path
	}
	resp, err := s.client.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func (s *oidcTestServer) status(t *testing.T) api.AuthStatusResponse {
	t.Helper()
	var status api.AuthStatusResponse
	if err := json.NewDecoder(s.get(t, "/api/auth/status").Body).Decode(&status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return status
}

// startLogin follows /api/auth/oidc/login and returns the provider's code
// and state for the callback.
func (s *oidcTestServer) startLogin(t *testing.T) (code, state string) {
	t.Helper()
	resp := s.get(t, "/api/auth/oidc/login")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("login status = %d, want 302", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if !strings.HasPrefix(location, s.issuer.server.URL+"/authorize?") {
		t.Fatalf("login redirected to %q, want the issuer", location)
	}
	return s.issuer.authorize(location)
}

func (s *oidcTestServer) callback(t *testing.T, code, state string) *http.Response {
	t.Helper()
	return s.get(t, "/api/auth/oidc/callback?"+url.Values{"code": {code}, "state": {state}}.Encode())
}

func TestOIDCSignInCreatesOwnerAndSession(t *testing.T) {
	srv := newOIDCTestServer(t, false)

	before := srv.status(t)
	if !before.OIDCEnabled || before.OIDCOnly || before.OIDCProvider != "Kanidm" {
		t.Fatalf("status OIDC fields = %+v", before)
	}
	if before.SetupRequired || before.Authenticated {
		t.Fatalf("fresh OIDC install: setup_required=%v authenticated=%v, want both false", before.SetupRequired, before.Authenticated)
	}

	code, state := srv.startLogin(t)
	resp := srv.callback(t, code, state)
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/" {
		t.Fatalf("callback = %d -> %q, want 302 -> /", resp.StatusCode, resp.Header.Get("Location"))
	}

	after := srv.status(t)
	if !after.Authenticated || after.AuthMethod != "oidc" || after.Username != "jesse" {
		t.Fatalf("after sign-in status = %+v", after)
	}
	if n, _ := srv.authService.UserCount(t.Context()); n != 1 {
		t.Fatalf("user count = %d, want 1", n)
	}

	// The state cookie is single use: replaying the callback fails.
	if replay := srv.callback(t, code, state); replay.StatusCode != http.StatusBadRequest {
		t.Fatalf("replayed callback = %d, want 400", replay.StatusCode)
	}
}

func TestOIDCFallsBackToUserInfo(t *testing.T) {
	srv := newOIDCTestServer(t, false)
	srv.issuer.omitName = true
	code, state := srv.startLogin(t)
	if resp := srv.callback(t, code, state); resp.StatusCode != http.StatusFound {
		t.Fatalf("callback = %d, want 302", resp.StatusCode)
	}
	if status := srv.status(t); !status.Authenticated {
		t.Fatalf("not signed in after userinfo fallback: %+v", status)
	}
}

func TestOIDCRejectsDisallowedUser(t *testing.T) {
	srv := newOIDCTestServer(t, false)
	srv.issuer.username = "mallory@idm.example"
	code, state := srv.startLogin(t)
	if resp := srv.callback(t, code, state); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("callback = %d, want 403", resp.StatusCode)
	}
	if status := srv.status(t); status.Authenticated {
		t.Fatal("disallowed user was signed in")
	}
	if n, _ := srv.authService.UserCount(t.Context()); n != 0 {
		t.Fatalf("user count = %d, want 0", n)
	}
}

func TestOIDCRejectsBadState(t *testing.T) {
	srv := newOIDCTestServer(t, false)
	code, _ := srv.startLogin(t)
	if resp := srv.callback(t, code, "forged"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged state = %d, want 400", resp.StatusCode)
	}

	// A callback without the state cookie (another browser) also fails.
	fresh := newOIDCTestServer(t, false)
	if resp := fresh.callback(t, "code", "state"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("callback without cookie = %d, want 400", resp.StatusCode)
	}
}

func TestOIDCBootstrapRejectsPasswordLogin(t *testing.T) {
	srv := newOIDCTestServer(t, false)
	resp, err := srv.client.Post(srv.server.URL+"/api/auth/login", "application/json", strings.NewReader(`{"password":""}`))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("empty-password login before any user = %d, want 409", resp.StatusCode)
	}
}

func TestOIDCOnlyDisablesPasswordAndPasskeys(t *testing.T) {
	srv := newOIDCTestServer(t, true)
	if _, err := srv.authService.SetupOwner(t.Context(), "jesse", "initial password"); err != nil {
		t.Fatalf("SetupOwner: %v", err)
	}
	status := srv.status(t)
	if !status.OIDCOnly || status.PasskeysEnabled {
		t.Fatalf("status = %+v, want oidc_only and no passkeys", status)
	}
	for _, path := range []string{"/api/auth/login", "/api/auth/passkey/login/begin", "/api/auth/passkey/login/finish"} {
		resp, err := srv.client.Post(srv.server.URL+path, "application/json", strings.NewReader(`{"username":"jesse","password":"initial password"}`))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s = %d, want 403", path, resp.StatusCode)
		}
	}
	code, state := srv.startLogin(t)
	if resp := srv.callback(t, code, state); resp.StatusCode != http.StatusFound {
		t.Fatalf("OIDC callback = %d, want 302", resp.StatusCode)
	}
	if status := srv.status(t); !status.Authenticated || status.Username != "jesse" {
		t.Fatalf("OIDC-only sign-in status = %+v", status)
	}
}
