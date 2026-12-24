package auth

import (
	"context"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// ResetFirstSelector spends the credential whose longest quota window resets
// soonest, because quota left over at a reset is lost. Ties rotate round-robin.
type ResetFirstSelector struct {
	ties RoundRobinSelector
}

// resetFirstKey orders credentials; the lowest rank wins, then the soonest reset.
type resetFirstKey struct {
	rank  int
	reset int64
}

const (
	// A subscription with no live window is tried first: one response reveals its
	// reset, and Claude and Codex windows only start counting once used.
	resetFirstRankProbe = iota
	resetFirstRankKnown
	// Credentials that never report quota (API keys, other providers) come last
	// so subscription quota that would expire is preferred.
	resetFirstRankUnreported
)

// resetFirstProbeGrace keeps a response that was already streaming when its window
// reset from counting as one that reported no new window.
const resetFirstProbeGrace = time.Hour

func (k resetFirstKey) less(other resetFirstKey) bool {
	if k.rank != other.rank {
		return k.rank < other.rank
	}
	return k.reset < other.reset
}

func resetFirstKeyFor(auth *Auth, now time.Time) resetFirstKey {
	if auth == nil || auth.AuthKind() != AuthKindOAuth {
		return resetFirstKey{rank: resetFirstRankUnreported}
	}
	switch auth.Provider {
	case "claude", "codex":
	default:
		return resetFirstKey{rank: resetFirstRankUnreported}
	}
	windows := QuotaWindows(auth.Provider, auth.Quota)
	if len(windows) == 0 {
		// A success that reported no quota ends the probe; otherwise a credential
		// whose responses never carry quota headers would take all the traffic.
		if auth.Quota.ObservedAt.IsZero() && !auth.LastInferenceVerifiedAt.After(auth.QuotaResetAt) {
			return resetFirstKey{rank: resetFirstRankProbe}
		}
		return resetFirstKey{rank: resetFirstRankUnreported}
	}
	longest := windows[len(windows)-1]
	if !longest.ResetAt.After(now) {
		if auth.LastInferenceVerifiedAt.After(longest.ResetAt.Add(resetFirstProbeGrace)) {
			return resetFirstKey{rank: resetFirstRankUnreported}
		}
		return resetFirstKey{rank: resetFirstRankProbe}
	}
	// Minute precision absorbs jitter from relative reset headers.
	return resetFirstKey{rank: resetFirstRankKnown, reset: longest.ResetAt.Round(time.Minute).Unix()}
}

// Pick selects the available credential whose longest window resets soonest.
func (s *ResetFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	if isAntigravityPromptCacheKeepalive(provider, auths, opts) {
		return nil, unboundKeepaliveError()
	}
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	available = preferCodexWebsocketAuths(ctx, provider, available)
	var best resetFirstKey
	var soonest []*Auth
	for _, auth := range available {
		key := resetFirstKeyFor(auth, now)
		if len(soonest) == 0 || key.less(best) {
			best, soonest = key, []*Auth{auth}
		} else if key == best {
			soonest = append(soonest, auth)
		}
	}
	return s.ties.Pick(ctx, provider, model, opts, soonest)
}

// resetFirstPredicateLocked narrows predicate to the ready entries that share the
// soonest reset at priority, so the round-robin path only rotates among ties.
func (s *authScheduler) resetFirstPredicateLocked(shards []*modelScheduler, preferWebsocket bool, priority int, predicate func(*scheduledAuth) bool, now time.Time) func(*scheduledAuth) bool {
	keyOf := func(entry *scheduledAuth) resetFirstKey {
		auth := entry.auth
		// Shards of other models keep an older snapshot; quota is account-wide.
		if provider := s.providers[entry.meta.providerKey]; provider != nil {
			if latest := provider.auths[auth.ID]; latest != nil {
				auth = latest.auth
			}
		}
		return resetFirstKeyFor(auth, now)
	}
	var best resetFirstKey
	found := false
	for _, shard := range shards {
		if shard == nil || shard.readyByPriority[priority] == nil {
			continue
		}
		bucket := shard.readyByPriority[priority]
		entries := bucket.all.flat
		if preferWebsocket && bucket.ws.pickFirst(predicate) != nil {
			entries = bucket.ws.flat
		}
		for _, entry := range entries {
			if !predicate(entry) {
				continue
			}
			if key := keyOf(entry); !found || key.less(best) {
				best, found = key, true
			}
		}
	}
	return func(entry *scheduledAuth) bool {
		return predicate(entry) && keyOf(entry) == best
	}
}
