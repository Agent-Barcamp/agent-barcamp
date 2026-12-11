package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Agent-Barcamp/agent-barcamp/internal/auth"
	"github.com/Agent-Barcamp/agent-barcamp/internal/store"
)

// refreshTimeout bounds one call to the identity provider.
const refreshTimeout = 15 * time.Second

// maxRefreshesPerRound bounds one round, so a large backlog spreads over
// several rounds instead of holding up shutdown.
const maxRefreshesPerRound = 500

// RefreshGroups refreshes, once, the groups of every workstation and web
// session whose refresh is due. A holder whose refresh fails keeps its
// groups until they are older than the refresh interval plus the grace
// period; after that they no longer count (see Config.Freshness).
func (s *Server) RefreshGroups(ctx context.Context) error {
	interval := s.cfg.Web.GroupsRefreshInterval
	if interval <= 0 || s.Sealer == nil {
		return nil
	}
	var errs []error
	for _, h := range []struct {
		kind   store.RefreshKind
		label  string
		tokens auth.Refresher
	}{
		{store.RefreshWorkstations, "workstation", s.WorkstationTokens},
		{store.RefreshWebSessions, "web", s.WebTokens},
	} {
		if h.tokens == nil {
			continue
		}
		fn := func(ctx context.Context, t store.RefreshTarget) (store.RefreshResult, error) {
			res, err := s.refreshOne(ctx, h.tokens, t)
			if err != nil {
				s.Metrics.groupRefreshes.WithLabelValues(h.label, "error").Inc()
				s.Log.Warn("group refresh failed; keeping stored groups for the grace period",
					"holder", h.label, "person", t.Person, "err", err)
				return res, err
			}
			s.Metrics.groupRefreshes.WithLabelValues(h.label, "ok").Inc()
			return res, nil
		}
		for range maxRefreshesPerRound {
			due, err := s.Store.RefreshNext(ctx, h.kind, time.Now().Add(-interval), fn)
			if err != nil {
				errs = append(errs, err)
				break
			}
			if !due {
				break
			}
		}
	}
	return errors.Join(errs...)
}

// refreshOne exchanges one stored refresh token for the person's current
// groups.
func (s *Server) refreshOne(ctx context.Context, tokens auth.Refresher, t store.RefreshTarget) (store.RefreshResult, error) {
	raw, err := s.Sealer.Open(t.RefreshToken, auth.PurposeRefreshToken)
	if err != nil {
		return store.RefreshResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	claims, next, err := tokens.Refresh(ctx, string(raw))
	if err != nil {
		return store.RefreshResult{}, err
	}
	if claims.Person != t.Person {
		return store.RefreshResult{}, fmt.Errorf("%w: token now names %q", auth.ErrRefresh, claims.Person)
	}
	return store.RefreshResult{
		DisplayName: claims.DisplayName, Groups: claims.Groups,
		RefreshToken: s.Sealer.Seal([]byte(next), auth.PurposeRefreshToken),
	}, nil
}

// refreshLoop runs RefreshGroups every minute (or every interval, if that
// is shorter) until ctx ends. Holders are only refreshed once their own
// interval has passed, so frequent rounds cost one query each.
func (s *Server) refreshLoop(ctx context.Context) {
	if s.cfg.Web.GroupsRefreshInterval <= 0 {
		return
	}
	ticker := time.NewTicker(min(time.Minute, s.cfg.Web.GroupsRefreshInterval))
	defer ticker.Stop()
	for {
		if err := s.RefreshGroups(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("group refresh round failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
