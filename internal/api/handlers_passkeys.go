package api

import (
	"encoding/json"
	"net/http"

	"github.com/obra/edition/internal/model"
)

// passkeySessionClaims rebuilds the session claims after a passkey action.
func (h *handlers) passkeySessionClaims(user *model.User) SessionClaims {
	return SessionClaims{
		UserID: user.ID, Username: user.Username, AuthMethod: "passkey", SessionVersion: user.SessionVersion,
	}
}

// passkeyAuthStatus describes the freshly signed-in passkey browser.
func (h *handlers) passkeyAuthStatus(r *http.Request, user *model.User) AuthStatusResponse {
	return h.auth.withOIDCStatus(AuthStatusResponse{
		AuthEnabled: h.auth.Enabled(), SetupRequired: false, Authenticated: true, AuthMethod: "passkey",
		Username: user.Username, PasskeyCount: user.PasskeyCount, PasskeysEnabled: h.passkeysEnabled(r),
	})
}

// beginPasskeyRegistration starts a WebAuthn registration ceremony for the
// signed-in database user.
func (h *handlers) beginPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims, ok := SessionFromContext(r.Context())
	if !ok || claims.UserID <= 0 || h.passkeys == nil {
		WriteError(w, http.StatusBadRequest, "passkey registration requires a database account")
		return
	}
	challengeID, options, err := h.passkeys.BeginRegistration(r.Context(), claims.UserID, requestOrigin(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"challenge_id": challengeID, "options": options})
}

// finishPasskeyRegistration stores the credential and upgrades the session to
// a passkey login.
func (h *handlers) finishPasskeyRegistration(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims, ok := SessionFromContext(r.Context())
	if !ok || claims.UserID <= 0 || h.passkeys == nil || h.authService == nil {
		WriteError(w, http.StatusBadRequest, "passkey registration requires a database account")
		return
	}
	var request struct {
		ChallengeID string          `json:"challenge_id"`
		Name        string          `json:"name"`
		Credential  json.RawMessage `json:"credential"`
	}
	if !decodeJSONBody(w, r, &request) {
		return
	}
	passkey, err := h.passkeys.FinishRegistration(r.Context(), claims.UserID, request.ChallengeID, request.Name, requestOrigin(r), request.Credential)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	user, err := h.authService.GetUserByID(r.Context(), claims.UserID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	h.auth.IssueSessionCookie(w, r, h.passkeySessionClaims(user))
	WriteJSON(w, http.StatusCreated, map[string]any{
		"passkey": passkey,
		"auth":    h.passkeyAuthStatus(r, user),
	})
}

// beginPasskeyLogin starts a discoverable or username-scoped login ceremony.
func (h *handlers) beginPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.auth.OIDCOnly() {
		WriteError(w, http.StatusForbidden, "passkey sign-in is disabled")
		return
	}
	if h.passkeys == nil {
		WriteError(w, http.StatusBadRequest, "passkeys are not available")
		return
	}
	if !allowRateLimited(w, r, h.passkeyBeginLimiter) {
		return
	}
	var request struct {
		Username string `json:"username"`
	}
	if r.ContentLength != 0 {
		if !decodeJSONBody(w, r, &request) {
			return
		}
	}
	challengeID, options, err := h.passkeys.BeginLogin(r.Context(), request.Username, requestOrigin(r))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"challenge_id": challengeID, "options": options})
}

// finishPasskeyLogin verifies the assertion and signs the browser in.
func (h *handlers) finishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if h.auth.OIDCOnly() {
		WriteError(w, http.StatusForbidden, "passkey sign-in is disabled")
		return
	}
	if h.passkeys == nil {
		WriteError(w, http.StatusBadRequest, "passkeys are not available")
		return
	}
	if h.loginLimiter != nil {
		allowed, retryAfter := h.loginLimiter.Allow(ClientIP(r))
		if !allowed {
			WriteRateLimited(w, retryAfter)
			return
		}
	}
	var request struct {
		ChallengeID string          `json:"challenge_id"`
		Credential  json.RawMessage `json:"credential"`
	}
	if !decodeJSONBody(w, r, &request) {
		return
	}
	user, err := h.passkeys.FinishLogin(r.Context(), request.ChallengeID, requestOrigin(r), request.Credential)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	h.auth.IssueSessionCookie(w, r, h.passkeySessionClaims(user))
	WriteJSON(w, http.StatusOK, h.passkeyAuthStatus(r, user))
}

// listPasskeys reports the signed-in user's registered passkeys.
func (h *handlers) listPasskeys(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	claims, ok := SessionFromContext(r.Context())
	if !ok || claims.UserID <= 0 || h.passkeys == nil || !h.auth.Enabled() {
		WriteJSON(w, http.StatusOK, map[string]any{"passkeys": []model.Passkey{}})
		return
	}
	passkeys, err := h.passkeys.ListPasskeys(r.Context(), claims.UserID)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{"passkeys": passkeys})
}

// deletePasskey removes one of the signed-in user's passkeys.
func (h *handlers) deletePasskey(w http.ResponseWriter, r *http.Request) {
	claims, ok := SessionFromContext(r.Context())
	if !ok || claims.UserID <= 0 || h.passkeys == nil {
		WriteError(w, http.StatusBadRequest, "passkey deletion requires a database account")
		return
	}
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := h.passkeys.DeletePasskey(r.Context(), claims.UserID, id); err != nil {
		writeServiceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
