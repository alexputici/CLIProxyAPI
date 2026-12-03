package auth

import (
	"context"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

const (
	// headroomShortWindowThreshold is the utilization fraction at which new
	// sessions start steering away from an account's short rolling window (e.g.
	// Claude 5h or Codex <= 6h) so active sticky sessions can finish on warm
	// prompt caches without hitting a hard 429 cliff together.
	headroomShortWindowThreshold = 0.80

	// headroomLongWindowThreshold is the utilization fraction at which new
	// sessions start steering away from an account's weekly window or weekly
	// model-scoped cap (e.g. Claude 7d / 7d_oi, Codex 7d).
	headroomLongWindowThreshold = 0.90

	// headroomShortWindowMaxMinutes classifies Codex windows up to 6 hours as
	// short rolling windows and longer windows as weekly windows.
	headroomShortWindowMaxMinutes = 6 * 60
)

type headroomTier int

const (
	// headroomTierProtectedOverflow is preferred for non-Fable Claude models:
	// the account has comfortable headroom for the requested model, AND its
	// Fable (7d_oi) cap is already exhausted, so its remaining weekly allowance
	// can only be spent on non-Fable models.
	headroomTierProtectedOverflow headroomTier = iota
	// headroomTierComfortable has active utilizations below soft ramp-off
	// thresholds (or no active observations yet).
	headroomTierComfortable
	// headroomTierTight is in the soft ramp-off zone (>= 80% short window or
	// >= 90% weekly/model cap, but < 100%). Used only when no comfortable
	// account is available.
	headroomTierTight
	// headroomTierExhausted has an active window already at >= 100% or
	// rejected. Used only as a last resort when every candidate is exhausted.
	headroomTierExhausted
)

// HeadroomFirstSelector routes new sessions using live provider rate-limit
// headers while leaving established sticky sessions untouched.
//
// For Claude and Codex OAuth credentials it:
//  1. Steers new sessions away from accounts nearing their 5h (>=80%) or
//     weekly/model-cap (>=90%) limits while comfortable accounts exist.
//  2. Avoids accounts whose active quota signal is already exhausted (>=100%
//     or rejected) until the window resets.
//  3. For non-Fable Claude models (Opus, Sonnet, Haiku), prefers comfortable
//     accounts whose Fable (7d_oi) cap is already exhausted so trapped
//     non-Fable weekly allowance is spent before accounts that still hold
//     Fable headroom.
//  4. Rotates round-robin across all candidates in the best available tier.
type HeadroomFirstSelector struct {
	mu         sync.Mutex
	lastPicked map[string]string
	maxKeys    int
}

// Pick applies normal priority, model eligibility, and transport preferences,
// narrows to the best headroom tier, and rotates round-robin within that tier.
func (s *HeadroomFirstSelector) Pick(ctx context.Context, provider, model string, opts cliproxyexecutor.Options, auths []*Auth) (*Auth, error) {
	_ = opts
	now := time.Now()
	available, err := getSelectorAvailableAuths(ctx, auths, provider, model, now)
	if err != nil {
		return nil, err
	}
	transportProvider := provider
	if provider == "mixed" && len(available) > 0 {
		transportProvider = available[0].Provider
		for _, candidate := range available[1:] {
			if !strings.EqualFold(candidate.Provider, transportProvider) {
				transportProvider = "mixed"
				break
			}
		}
	}
	available = preferCodexWebsocketAuths(ctx, transportProvider, available)

	fableModel := isClaudeOverageIncludedModel(model, available, now)

	bestTier := headroomTierExhausted + 1
	preferred := make([]*Auth, 0, len(available))
	for _, candidate := range available {
		tier := candidateHeadroomTier(candidate, model, fableModel, now)
		if tier < bestTier {
			bestTier = tier
			preferred = preferred[:0]
		}
		if tier == bestTier {
			preferred = append(preferred, candidate)
		}
	}
	if len(preferred) == 0 {
		preferred = available
	}

	key := provider + ":" + canonicalModelLookupKey(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lastPicked == nil {
		s.lastPicked = make(map[string]string)
	}
	limit := s.maxKeys
	if limit <= 0 {
		limit = 4096
	}
	if _, ok := s.lastPicked[key]; !ok && len(s.lastPicked) >= limit {
		s.lastPicked = make(map[string]string)
	}
	picked := preferred[successorIndex(preferred, s.lastPicked[key])]
	s.lastPicked[key] = picked.ID
	return picked, nil
}

func candidateHeadroomTier(auth *Auth, model string, fableModel bool, now time.Time) headroomTier {
	if auth == nil || auth.AuthKind() != AuthKindOAuth {
		return headroomTierComfortable
	}
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "claude":
		return claudeHeadroomTier(auth, model, fableModel, now)
	case "codex":
		return codexHeadroomTier(auth, now)
	default:
		return headroomTierComfortable
	}
}

func isClaudeOverageIncludedModel(model string, candidates []*Auth, now time.Time) bool {
	if strings.Contains(strings.ToLower(canonicalModelLookupKey(model)), "fable") {
		return true
	}
	for _, candidate := range candidates {
		if candidate == nil || !strings.EqualFold(strings.TrimSpace(candidate.Provider), "claude") {
			continue
		}
		stateModel := model
		if candidate.fundingStateModel != "" {
			stateModel = candidate.fundingStateModel
			if strings.Contains(strings.ToLower(canonicalModelLookupKey(stateModel)), "fable") {
				return true
			}
		}
		if state := existingModelState(candidate, stateModel); state != nil {
			if _, ok := activeClaudeWindow(state.Quota, "7d_oi", now); ok {
				return true
			}
		}
	}
	return false
}

type claudeWindowReading struct {
	utilization float64
	hasUtil     bool
	rejected    bool
}

func activeClaudeWindow(quota QuotaState, window string, now time.Time) (claudeWindowReading, bool) {
	if len(quota.Signals) == 0 {
		return claudeWindowReading{}, false
	}
	reset := parseWeeklyResetTime(strings.TrimSpace(quota.Signals[claudeUnifiedWindowHeader(window, "reset")]))
	if reset.IsZero() {
		return claudeWindowReading{}, false
	}
	reset = withinAWeek(reset, quota.ObservedAt)
	if !reset.After(now) {
		return claudeWindowReading{}, false
	}
	status := strings.ToLower(strings.TrimSpace(quota.Signals[claudeUnifiedWindowHeader(window, "status")]))
	rejected := status == "rejected"
	rawUtil := strings.TrimSpace(quota.Signals[claudeUnifiedWindowHeader(window, "utilization")])
	var util float64
	hasUtil := false
	if rawUtil != "" {
		if parsed, errParse := strconv.ParseFloat(rawUtil, 64); errParse == nil && !math.IsNaN(parsed) && !math.IsInf(parsed, 0) && parsed >= 0 {
			util = parsed
			hasUtil = true
		}
	}
	if !rejected && !hasUtil {
		return claudeWindowReading{}, false
	}
	return claudeWindowReading{
		utilization: util,
		hasUtil:     hasUtil,
		rejected:    rejected,
	}, true
}

// newestActiveClaudeWindow scans the credential's quota snapshots and returns
// the freshest active reading for window, or false if none is active at now.
func newestActiveClaudeWindow(auth *Auth, window string, now time.Time) (claudeWindowReading, bool) {
	var best claudeWindowReading
	var bestAt time.Time
	found := false
	consider := func(q QuotaState) {
		reading, ok := activeClaudeWindow(q, window, now)
		if !ok {
			return
		}
		if !found || q.ObservedAt.After(bestAt) {
			best = reading
			bestAt = q.ObservedAt
			found = true
		}
	}
	consider(auth.Quota)
	for _, state := range auth.ModelStates {
		if state != nil {
			consider(state.Quota)
		}
	}
	return best, found
}

func claudeScopedWindowFromKey(headerKey string) (string, bool) {
	if window, ok := claudeUnifiedWindowName(headerKey); ok {
		return window, true
	}
	lower := strings.ToLower(strings.TrimSpace(headerKey))
	rest, hasPrefix := strings.CutPrefix(lower, "anthropic-ratelimit-unified-")
	if !hasPrefix {
		return "", false
	}
	window, hasSuffix := strings.CutSuffix(rest, "-utilization")
	if !hasSuffix || window == "" || window == "overage" {
		return "", false
	}
	return window, true
}

func classifyReading(reading claudeWindowReading, threshold float64) headroomTier {
	if reading.rejected || (reading.hasUtil && reading.utilization >= 1.0) {
		return headroomTierExhausted
	}
	if reading.hasUtil && reading.utilization >= threshold {
		return headroomTierTight
	}
	return headroomTierComfortable
}

func claudeHeadroomTier(auth *Auth, model string, fableModel bool, now time.Time) headroomTier {
	tier := headroomTierComfortable
	raise := func(next headroomTier) {
		if next > tier {
			tier = next
		}
	}

	if r5h, ok := newestActiveClaudeWindow(auth, "5h", now); ok {
		raise(classifyReading(r5h, headroomShortWindowThreshold))
	}
	if r7d, ok := newestActiveClaudeWindow(auth, "7d", now); ok {
		raise(classifyReading(r7d, headroomLongWindowThreshold))
	}

	// Check any model-scoped 7d_* caps on the requested model's own state.
	// Skip 7d_oi here because the shared Fable cap is classified once below
	// using the freshest observation across Fable model versions.
	stateModel := model
	if auth.fundingStateModel != "" {
		stateModel = auth.fundingStateModel
	}
	if state := existingModelState(auth, stateModel); state != nil {
		for key := range state.Quota.Signals {
			window, ok := claudeScopedWindowFromKey(key)
			if !ok || window == "5h" || window == "7d" || window == "7d_oi" {
				continue
			}
			if scoped, active := activeClaudeWindow(state.Quota, window, now); active {
				raise(classifyReading(scoped, headroomLongWindowThreshold))
			}
		}
	}

	// Check the shared Fable cap (7d_oi) across Fable model versions.
	fableReading, hasFable := newestActiveClaudeWindow(auth, "7d_oi", now)
	if fableModel {
		if hasFable {
			raise(classifyReading(fableReading, headroomLongWindowThreshold))
		}
		return tier
	}

	// Non-Fable Claude model (Opus, Sonnet, Haiku): if this account has
	// comfortable headroom and its Fable cap is already exhausted, prefer it
	// so trapped non-Fable weekly allowance is spent first.
	if tier == headroomTierComfortable && hasFable && classifyReading(fableReading, headroomLongWindowThreshold) == headroomTierExhausted {
		return headroomTierProtectedOverflow
	}
	return tier
}

func codexHeadroomTier(auth *Auth, now time.Time) headroomTier {
	if withinAWeek(codexCreditUntil(auth), auth.Quota.ObservedAt).After(now) {
		return headroomTierExhausted
	}
	tier := headroomTierComfortable
	for _, window := range []string{"primary", "secondary"} {
		reset := withinAWeek(codexWindowReset(auth, window), auth.Quota.ObservedAt)
		if reset.IsZero() || !reset.After(now) {
			continue
		}
		used, errUsed := strconv.ParseFloat(codexQuotaSignal(auth, "x-codex-"+window+"-used-percent"), 64)
		if errUsed != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
			continue
		}
		fraction := used / 100.0
		threshold := headroomLongWindowThreshold
		if mins, errMins := strconv.ParseInt(codexQuotaSignal(auth, "x-codex-"+window+"-window-minutes"), 10, 64); errMins == nil && mins > 0 && mins <= headroomShortWindowMaxMinutes {
			threshold = headroomShortWindowThreshold
		}
		if fraction >= 1.0 {
			return headroomTierExhausted
		}
		if fraction >= threshold && tier < headroomTierTight {
			tier = headroomTierTight
		}
	}
	return tier
}
