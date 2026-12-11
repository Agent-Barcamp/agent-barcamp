package auth

import (
	"context"
	"time"
)

type identityKey struct{}

// WithIdentity returns a context that carries an identity the caller has
// already authenticated. The web UI uses it to call the API handler in
// process as the signed-in person; nothing outside the process can set it.
func WithIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// IdentityFrom returns the identity set by WithIdentity.
func IdentityFrom(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

// Freshness decides whether stored groups still count. Groups come from the
// identity provider at sign-in and are refreshed periodically with a refresh
// token; groups not refreshed within MaxAge no longer grant anything, so a
// person removed from a group loses its access even if refreshing fails.
type Freshness struct {
	// MaxAge is the refresh interval plus the grace period; zero keeps
	// stored groups forever.
	MaxAge time.Duration
}

// Groups returns the groups that count at now for groups last refreshed at
// refreshedAt.
func (f Freshness) Groups(groups []string, refreshedAt, now time.Time) []string {
	if f.MaxAge > 0 && now.Sub(refreshedAt) > f.MaxAge {
		return nil
	}
	return groups
}
