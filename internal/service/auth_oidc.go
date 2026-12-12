package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// oidcUsernameStrip removes characters a local Edition username cannot hold.
var oidcUsernameStrip = regexp.MustCompile(`[^a-z0-9._-]+`)

// ResolveOIDCOwner maps an identity already verified and allowlisted by the
// OIDC handler onto a local account. Edition is single-user: when no account
// exists, the first OIDC sign-in creates the owner with an unusable random
// password; when exactly one exists, every allowed identity signs in as it.
// With several accounts the identity must name one of them.
func (s *AuthService) ResolveOIDCOwner(ctx context.Context, identity string) (*AuthUserRef, error) {
	count, err := countUsers(ctx, s.db)
	if err != nil {
		return nil, err
	}
	switch {
	case count == 0:
		user, err := s.SetupOwner(ctx, OIDCLocalUsername(identity), randomPassword())
		if errors.Is(err, ErrConflict) {
			// A concurrent first sign-in won the race; fall through to it.
			return s.ResolveOIDCOwner(ctx, identity)
		}
		if err != nil {
			return nil, fmt.Errorf("create owner from oidc identity: %w", err)
		}
		return &AuthUserRef{ID: user.ID, Username: user.Username, SessionVersion: user.SessionVersion}, nil
	case count == 1:
		user, _, err := s.getUser(ctx, s.db, `ORDER BY id LIMIT 1`)
		if err != nil {
			return nil, err
		}
		return &AuthUserRef{ID: user.ID, Username: user.Username, SessionVersion: user.SessionVersion, PasskeyCount: user.PasskeyCount}, nil
	}
	user, err := s.GetUserByUsername(ctx, OIDCLocalUsername(identity))
	if errors.Is(err, ErrNotFound) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	return &AuthUserRef{ID: user.ID, Username: user.Username, SessionVersion: user.SessionVersion, PasskeyCount: user.PasskeyCount}, nil
}

// AuthUserRef is the subset of a user the session layer needs.
type AuthUserRef struct {
	ID             int64
	Username       string
	SessionVersion int
	PasskeyCount   int
}

// OIDCLocalUsername derives a valid local username from an OIDC identity:
// the part before any "@" (Kanidm SPNs look like name@domain), lowercased,
// with unsupported characters removed. It falls back to "owner".
func OIDCLocalUsername(identity string) string {
	name := normalizeUsername(identity)
	if at := strings.IndexByte(name, '@'); at > 0 {
		name = name[:at]
	}
	name = oidcUsernameStrip.ReplaceAllString(name, "")
	if len(name) > usernameMaxLen {
		name = name[:usernameMaxLen]
	}
	if !validUsername(name) {
		return "owner"
	}
	return name
}

// randomPassword returns a 64-character hex secret nobody knows, so an
// OIDC-created owner has no working password until reset-password sets one.
func randomPassword() string {
	raw := make([]byte, 32)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)
}
