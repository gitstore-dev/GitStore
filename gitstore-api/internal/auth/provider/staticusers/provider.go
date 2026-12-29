// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (c) 2026 GitStore contributors
package staticusers

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gitstore-dev/gitstore/api/internal/auth"
	"github.com/gitstore-dev/gitstore/api/internal/config"
	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
)

type refreshClaims struct{ jwt.RegisteredClaims }

func (c refreshClaims) GetExpirationTime() (*jwt.NumericDate, error) {
	if c.ExpiresAt == nil {
		return nil, nil
	}
	return jwt.NewNumericDate(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)), nil
}

type StaticUsersProvider struct {
	mu                        sync.RWMutex
	users                     map[string]UserEntry
	path                      string
	jwtSecret                 []byte
	jwtIssuer                 string
	jwtDuration, refreshGrace time.Duration
	revocations               RevocationStore
	logger                    *zap.Logger
}

// RevocationStore is the shared session-revocation contract used by every API
// replica. Production wires the Scylla implementation; tests and the memdb
// backend use an in-process implementation.
type RevocationStore interface {
	RevokeSession(ctx context.Context, jti string, expiresAt time.Time) error
	IsSessionRevoked(ctx context.Context, jti string) (bool, error)
	ConsumeSession(ctx context.Context, jti string, expiresAt time.Time) (bool, error)
}

func New(cfg config.AuthConfig, logger *zap.Logger) (*StaticUsersProvider, error) {
	return NewWithRevocationStore(cfg, logger, newMemoryRevocationStore())
}

func NewDirectory(cfg config.StaticUsersConfig, logger *zap.Logger) (*StaticUsersProvider, error) {
	path := cfg.UsersFile
	if path == "" {
		path = "users.yaml"
	}
	users, err := loadUsers(path)
	if err != nil {
		return nil, err
	}
	return &StaticUsersProvider{users: users, path: path, logger: logger}, nil
}

func NewWithRevocationStore(cfg config.AuthConfig, logger *zap.Logger, revocations RevocationStore) (*StaticUsersProvider, error) {
	path := cfg.StaticUsers.UsersFile
	if path == "" {
		path = "users.yaml"
	}
	users, err := loadUsers(path)
	if err != nil {
		return nil, err
	}
	if cfg.StaticUsers.JWT.Secret == "" {
		return nil, errors.New("staticusers: GITSTORE_API__AUTHENTICATION__SIMPLE__JWT__SECRET is required")
	}
	issuer := cfg.StaticUsers.JWT.Issuer
	if issuer == "" {
		issuer = "gitstore"
	}
	issuer = strings.TrimSuffix(issuer, "/") + "/static-users"
	// A zero TTL/RefreshGrace means "not set" (config.Load always defaults
	// these to non-zero); a negative value is used as-is — tests rely on it
	// to construct an already-expired token.
	duration := 24 * time.Hour
	if cfg.StaticUsers.JWT.TTL != 0 {
		duration = cfg.StaticUsers.JWT.TTL
	}
	grace := time.Minute
	if cfg.StaticUsers.JWT.RefreshGrace != 0 {
		grace = cfg.StaticUsers.JWT.RefreshGrace
	}
	if revocations == nil {
		return nil, errors.New("staticusers: revocation store is required")
	}
	return &StaticUsersProvider{users: users, path: path, jwtSecret: []byte(cfg.StaticUsers.JWT.Secret), jwtIssuer: issuer, jwtDuration: duration, refreshGrace: grace, revocations: revocations, logger: logger}, nil
}
func (p *StaticUsersProvider) Name() string { return "simple" }
func (p *StaticUsersProvider) Shutdown()    {}

// SameAuthentication reports whether two providers have the same loaded
// authentication material without exposing that material to callers.
func (p *StaticUsersProvider) SameAuthentication(other *StaticUsersProvider) bool {
	if p == nil || other == nil {
		return false
	}
	p.mu.RLock()
	users := maps.Clone(p.users)
	p.mu.RUnlock()
	other.mu.RLock()
	equal := maps.EqualFunc(users, other.users, func(a, b UserEntry) bool { return reflect.DeepEqual(a, b) })
	other.mu.RUnlock()
	return equal && string(p.jwtSecret) == string(other.jwtSecret) &&
		p.jwtIssuer == other.jwtIssuer && p.jwtDuration == other.jwtDuration &&
		p.refreshGrace == other.refreshGrace
}
func (p *StaticUsersProvider) Capabilities() auth.Capability {
	if len(p.jwtSecret) == 0 {
		return auth.CapUserLookup
	}
	return auth.CapAuthenticate | auth.CapIssueSession | auth.CapIntrospect | auth.CapUserLookup
}
func (p *StaticUsersProvider) Reload() error {
	users, err := loadUsers(p.path)
	if err != nil {
		return err
	}
	p.mu.Lock()
	p.users = users
	p.mu.Unlock()
	if p.logger != nil {
		p.logger.Info("simple user list reloaded", zap.String("path", p.path))
	}
	return nil
}
func (p *StaticUsersProvider) Usernames() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.users))
	for name, user := range p.users {
		if user.Kind != "ServiceAccount" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// LocalServiceAccounts returns a snapshot from the same validated
// configuration used by this provider.
func (p *StaticUsersProvider) LocalServiceAccounts() []LocalServiceAccount {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return localServiceAccounts(p.users)
}

func (p *StaticUsersProvider) Authenticate(ctx context.Context, req auth.AuthRequest) (*auth.Principal, auth.Decision, error) {
	if len(p.jwtSecret) == 0 {
		return nil, auth.Deny(p.Name(), "directory-only provider"), auth.ErrNotSupported
	}
	h := req.Header.Get("Authorization")
	if h == "" {
		return nil, auth.Challenge(p.Name(), "no authorization header"), nil
	}
	if token, ok := strings.CutPrefix(h, "Bearer "); ok {
		return p.authenticateBearer(ctx, token)
	}
	if basic, ok := strings.CutPrefix(h, "Basic "); ok {
		return p.authenticateBasic(basic)
	}
	return nil, auth.Challenge(p.Name(), "unrecognized authorization scheme"), nil
}
func (p *StaticUsersProvider) authenticateBasic(encoded string) (*auth.Principal, auth.Decision, error) {
	b, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, auth.Challenge(p.Name(), "invalid basic auth encoding"), nil
	}
	parts := strings.SplitN(string(b), ":", 2)
	if len(parts) != 2 {
		return nil, auth.Challenge(p.Name(), "malformed basic auth credentials"), nil
	}
	p.mu.RLock()
	u, ok := p.users[parts[0]]
	p.mu.RUnlock()
	if !ok || u.Kind == "ServiceAccount" {
		return nil, auth.Challenge(p.Name(), "unknown username"), nil
	}
	if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(parts[1])) != nil {
		return nil, auth.Challenge(p.Name(), "invalid password"), nil
	}
	return &auth.Principal{Subject: parts[0], Issuer: p.jwtIssuer, AuthMethod: p.Name()}, auth.Allow(p.Name(), "valid basic auth"), nil
}
func (p *StaticUsersProvider) authenticateBearer(ctx context.Context, token string) (*auth.Principal, auth.Decision, error) {
	claims := &jwt.RegisteredClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return p.jwtSecret, nil
	}, jwt.WithLeeway(2*time.Minute), jwt.WithExpirationRequired())
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, auth.Deny(p.Name(), "token has expired"), nil
		}
		return nil, auth.Challenge(p.Name(), "jwt parse failed: "+err.Error()), nil
	}
	if !parsed.Valid {
		return nil, auth.Challenge(p.Name(), "jwt invalid"), nil
	}
	if claims.Issuer != p.jwtIssuer {
		return nil, auth.Challenge(p.Name(), "jwt issuer is not accepted"), nil
	}
	if strings.TrimSpace(claims.Subject) == "" || strings.TrimSpace(claims.ID) == "" {
		return nil, auth.Challenge(p.Name(), "jwt subject and jti are required"), nil
	}
	if !auth.ValidExternalUsername(claims.Subject) {
		return nil, auth.Deny(p.Name(), "reserved or invalid username"), nil
	}
	revoked, revokeErr := p.revocations.IsSessionRevoked(ctx, claims.ID)
	if revokeErr != nil {
		return nil, auth.Deny(p.Name(), "session revocation state unavailable"), fmt.Errorf("staticusers: check session revocation: %w", revokeErr)
	}
	if revoked {
		return nil, auth.Deny(p.Name(), "token has been revoked"), nil
	}
	pr := &auth.Principal{Subject: claims.Subject, Issuer: claims.Issuer, AuthMethod: p.Name(), TokenID: claims.ID}
	if claims.ExpiresAt != nil {
		pr.ExpiresAt = claims.ExpiresAt.Time
	}
	return pr, auth.Allow(p.Name(), "valid jwt"), nil
}
func (p *StaticUsersProvider) IssueSession(_ context.Context, subject string) (string, time.Time, error) {
	if len(p.jwtSecret) == 0 {
		return "", time.Time{}, auth.ErrNotSupported
	}
	return p.issueToken(subject)
}
func (p *StaticUsersProvider) issueToken(subject string) (string, time.Time, error) {
	p.mu.RLock()
	user, active := p.users[subject]
	p.mu.RUnlock()
	if !active || user.Kind == "ServiceAccount" {
		return "", time.Time{}, fmt.Errorf("staticusers: subject %q is not active: %w", subject, ErrUserNotFound)
	}
	now := time.Now()
	exp := now.Add(p.jwtDuration)
	jti, err := generateJTI()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("staticusers: generate jti: %w", err)
	}
	c := jwt.RegisteredClaims{Subject: subject, Issuer: p.jwtIssuer, IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(exp), ID: jti}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(p.jwtSecret)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("staticusers: sign token: %w", err)
	}
	return signed, exp, nil
}
func (p *StaticUsersProvider) RevokeSession(ctx context.Context, jti string, expiresAt time.Time) error {
	if len(p.jwtSecret) == 0 {
		return auth.ErrNotSupported
	}
	until := expiresAt.Add(2 * time.Minute)
	if until.Before(time.Now()) {
		until = time.Now().Add(2 * time.Minute)
	}
	return p.revocations.RevokeSession(ctx, jti, until)
}
func (p *StaticUsersProvider) RefreshSession(ctx context.Context, old string) (string, time.Time, error) {
	if len(p.jwtSecret) == 0 {
		return "", time.Time{}, auth.ErrNotSupported
	}
	c := &refreshClaims{}
	_, err := jwt.ParseWithClaims(old, c, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, errors.New("unexpected signing method")
		}
		return p.jwtSecret, nil
	}, jwt.WithLeeway(2*time.Minute), jwt.WithExpirationRequired())
	if err != nil {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh: %w", auth.ErrInvalidToken)
	}
	if c.Issuer != p.jwtIssuer || strings.TrimSpace(c.Subject) == "" {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh: %w", auth.ErrInvalidToken)
	}
	if c.ID == "" {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh token has no jti: %w", auth.ErrInvalidToken)
	}
	if c.ExpiresAt != nil && time.Now().After(c.ExpiresAt.Time.Add(p.refreshGrace)) {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh: %w", auth.ErrTokenTooOld)
	}
	revoked, revokeErr := p.revocations.IsSessionRevoked(ctx, c.ID)
	if revokeErr != nil {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh revocation check: %w", revokeErr)
	}
	if revoked {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh: %w", auth.ErrTokenRevoked)
	}
	p.mu.RLock()
	user, active := p.users[c.Subject]
	p.mu.RUnlock()
	if !active || user.Kind == "ServiceAccount" {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh subject is no longer active: %w", auth.ErrInvalidToken)
	}
	revokeUntil := time.Now().Add(2 * time.Minute)
	if c.ExpiresAt != nil && c.ExpiresAt.Time.Add(2*time.Minute).After(revokeUntil) {
		revokeUntil = c.ExpiresAt.Time.Add(2 * time.Minute)
	}
	consumed, revokeErr := p.revocations.ConsumeSession(ctx, c.ID, revokeUntil)
	if revokeErr != nil {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh revoke old session: %w", revokeErr)
	}
	if !consumed {
		return "", time.Time{}, fmt.Errorf("staticusers: refresh: %w", auth.ErrTokenRevoked)
	}
	return p.issueToken(c.Subject)
}

func (p *StaticUsersProvider) GetBySubject(_ context.Context, s string) (*auth.UserProfile, error) {
	p.mu.RLock()
	name, user, ok := resolveUser(p.users, s)
	p.mu.RUnlock()
	if !ok {
		return nil, ErrUserNotFound
	}
	return profileFor(name, user), nil
}
func (p *StaticUsersProvider) ListGroups(ctx context.Context, s string) ([]string, error) {
	profile, err := p.GetBySubject(ctx, s)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), profile.Groups...), nil
}
func (p *StaticUsersProvider) SearchUsers(_ context.Context, q string, limit int) ([]*auth.UserProfile, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*auth.UserProfile, 0)
	if exact, ok := p.users[q]; ok && exact.Kind != "ServiceAccount" {
		out = append(out, profileFor(q, exact))
		if limit > 0 && len(out) >= limit {
			return out, nil
		}
	}
	exactName := q
	q = strings.ToLower(q)
	usernames := make([]string, 0, len(p.users))
	for username := range p.users {
		usernames = append(usernames, username)
	}
	sort.Strings(usernames)
	for _, username := range usernames {
		u := p.users[username]
		if username == exactName && u.Kind != "ServiceAccount" {
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(username), q) || strings.Contains(strings.ToLower(u.FullName), q) || strings.Contains(strings.ToLower(u.PrimaryEmail), q) {
			out = append(out, profileFor(username, u))
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
func (p *StaticUsersProvider) UpsertProfile(context.Context, *auth.UserProfile) error {
	return auth.ErrNotSupported
}
func (p *StaticUsersProvider) Deactivate(context.Context, string) error { return auth.ErrNotSupported }

type memoryRevocationStore struct {
	mu      sync.RWMutex
	entries map[string]time.Time
}

func newMemoryRevocationStore() *memoryRevocationStore {
	return &memoryRevocationStore{entries: map[string]time.Time{}}
}
func (b *memoryRevocationStore) RevokeSession(_ context.Context, j string, e time.Time) error {
	b.mu.Lock()
	b.entries[j] = e
	b.mu.Unlock()
	return nil
}
func (b *memoryRevocationStore) IsSessionRevoked(_ context.Context, j string) (bool, error) {
	now := time.Now()
	b.mu.RLock()
	expiresAt, ok := b.entries[j]
	b.mu.RUnlock()
	if !ok {
		return false, nil
	}
	if now.After(expiresAt) {
		b.mu.Lock()
		delete(b.entries, j)
		b.mu.Unlock()
		return false, nil
	}
	return true, nil
}

func (b *memoryRevocationStore) ConsumeSession(_ context.Context, j string, expiresAt time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, ok := b.entries[j]; ok && time.Now().Before(current) {
		return false, nil
	}
	b.entries[j] = expiresAt
	return true, nil
}

var _ auth.AuthNProvider = (*StaticUsersProvider)(nil)
var _ auth.UserDirProvider = (*StaticUsersProvider)(nil)
