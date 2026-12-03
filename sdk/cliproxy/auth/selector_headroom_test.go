package auth

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func claudeAuthWithQuota(id string, now time.Time, shared map[string]string, modelSignals map[string]map[string]string) *Auth {
	a := &Auth{
		ID:         id,
		Provider:   "claude",
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}
	if len(shared) > 0 {
		h := http.Header{}
		for k, v := range shared {
			h.Set(k, v)
		}
		a.Quota.ObserveResponseHeadersForProvider("claude", h, now)
	}
	if len(modelSignals) > 0 {
		a.ModelStates = make(map[string]*ModelState, len(modelSignals))
		for model, signals := range modelSignals {
			st := &ModelState{}
			h := http.Header{}
			for k, v := range signals {
				h.Set(k, v)
			}
			st.Quota.ObserveResponseHeadersForProvider("claude", h, now)
			a.ModelStates[model] = st
		}
	}
	return a
}

func codexAuthWithQuota(id string, now time.Time, signals map[string]string) *Auth {
	a := &Auth{
		ID:         id,
		Provider:   "codex",
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}
	if len(signals) > 0 {
		h := http.Header{}
		for k, v := range signals {
			h.Set(k, v)
		}
		a.Quota.ObserveResponseHeadersForProvider("codex", h, now)
	}
	return a
}

func unixStr(t time.Time) string {
	return strconv.FormatInt(t.Unix(), 10)
}

func TestHeadroomFirstClaudeRealWorldSplit(t *testing.T) {
	now := time.Now()
	reset5h := unixStr(now.Add(3 * time.Hour))
	reset7dSoon := unixStr(now.Add(72 * time.Hour))
	reset7dLater := unixStr(now.Add(120 * time.Hour))

	// Mirrors the live pool:
	// - amp: 94% 5h, 15% 7d, 31% Fable (only account with Fable room)
	// - lab: 97% 7d, 100% Fable (tight on 7d, Fable exhausted)
	// - gmail & personal: 50% 7d, 100% Fable (trapped non-Fable weekly room)
	amp := claudeAuthWithQuota("amp", now, map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.94",
		"Anthropic-Ratelimit-Unified-5h-Reset":       reset5h,
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.15",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7dSoon,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.31",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7dSoon,
		},
	})
	lab := claudeAuthWithQuota("lab", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.97",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7dSoon,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7dSoon,
		},
	})
	gmail := claudeAuthWithQuota("gmail", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.50",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7dLater,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7dLater,
		},
	})
	personal := claudeAuthWithQuota("personal", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.50",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7dLater,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7dLater,
		},
	})
	pool := []*Auth{amp, gmail, lab, personal}

	selector := &HeadroomFirstSelector{}

	// Non-Fable (Opus) must rotate strictly between gmail and personal,
	// avoiding both lab (97% 7d) and amp (94% 5h + Fable headroom).
	var opusPicks []string
	for range 4 {
		got, err := selector.Pick(t.Context(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, pool)
		if err != nil {
			t.Fatalf("opus pick failed: %v", err)
		}
		opusPicks = append(opusPicks, got.ID)
	}
	wantOpus := []string{"gmail", "personal", "gmail", "personal"}
	for i := range wantOpus {
		if opusPicks[i] != wantOpus[i] {
			t.Fatalf("opus picks = %v, want %v", opusPicks, wantOpus)
		}
	}

	// Fable (both 5-2 and 5-1) must pick amp straight away, skipping the three
	// Fable-exhausted accounts.
	for _, model := range []string{"claude-fable-5-2", "claude-fable-5-1"} {
		got, err := selector.Pick(t.Context(), "claude", model, cliproxyexecutor.Options{}, pool)
		if err != nil {
			t.Fatalf("%s pick failed: %v", model, err)
		}
		if got.ID != "amp" {
			t.Fatalf("%s picked %q, want amp", model, got.ID)
		}
	}

	// Even after amp's 5h window resets (expired reset timestamp), Opus must
	// still prefer gmail/personal (Tier 0) over amp (Tier 1) to protect amp's
	// Fable room.
	ampReset := claudeAuthWithQuota("amp", now, map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.94",
		"Anthropic-Ratelimit-Unified-5h-Reset":       unixStr(now.Add(-time.Minute)),
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.15",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7dSoon,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.31",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7dSoon,
		},
	})
	poolAfter5h := []*Auth{ampReset, gmail, lab, personal}
	for range 4 {
		got, err := selector.Pick(t.Context(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, poolAfter5h)
		if err != nil {
			t.Fatalf("post-5h opus pick failed: %v", err)
		}
		if got.ID != "gmail" && got.ID != "personal" {
			t.Fatalf("post-5h opus picked %q, want gmail or personal", got.ID)
		}
	}
}

func TestHeadroomFirstRampOffThresholds(t *testing.T) {
	now := time.Now()
	reset5h := unixStr(now.Add(2 * time.Hour))
	reset7d := unixStr(now.Add(72 * time.Hour))

	tight5h := claudeAuthWithQuota("a-tight-5h", now, map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.80",
		"Anthropic-Ratelimit-Unified-5h-Reset":       reset5h,
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.10",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)
	tight7d := claudeAuthWithQuota("b-tight-7d", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.90",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)
	comfy := claudeAuthWithQuota("c-comfy", now, map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.79",
		"Anthropic-Ratelimit-Unified-5h-Reset":       reset5h,
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.89",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)
	unknown := &Auth{
		ID:         "d-unknown",
		Provider:   "claude",
		Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth},
	}

	selector := &HeadroomFirstSelector{}
	pool := []*Auth{tight5h, tight7d, comfy, unknown}

	// Only comfy and unknown should be picked while comfortable accounts exist.
	got1, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, pool)
	if err != nil || got1.ID != "c-comfy" {
		t.Fatalf("pick 1 = %v (%v), want c-comfy", got1, err)
	}
	got2, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, pool)
	if err != nil || got2.ID != "d-unknown" {
		t.Fatalf("pick 2 = %v (%v), want d-unknown", got2, err)
	}

	// When only tight accounts remain, rotate across them.
	tightOnly := []*Auth{tight5h, tight7d}
	got3, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, tightOnly)
	if err != nil || got3.ID != "a-tight-5h" {
		t.Fatalf("tight pick 1 = %v (%v), want a-tight-5h", got3, err)
	}
	got4, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, tightOnly)
	if err != nil || got4.ID != "b-tight-7d" {
		t.Fatalf("tight pick 2 = %v (%v), want b-tight-7d", got4, err)
	}
}

func TestHeadroomFirstFableTightDoesNotDemoteOpus(t *testing.T) {
	now := time.Now()
	reset7d := unixStr(now.Add(72 * time.Hour))

	// Account a has 92% Fable cap (tight for Fable) but only 46% 7d (comfortable for Opus).
	a := claudeAuthWithQuota("a", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.46",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.92",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})
	// Account b has 30% Fable cap and 30% 7d (comfortable for both).
	b := claudeAuthWithQuota("b", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.30",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.30",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})

	selector := &HeadroomFirstSelector{}
	// Fable must avoid a (92% >= 90%) and pick b.
	gotFable, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || gotFable.ID != "b" {
		t.Fatalf("fable pick = %v (%v), want b", gotFable, err)
	}
	// Opus sees both a and b as comfortable (Tier 1) and rotates across both.
	gotOpus1, err := selector.Pick(t.Context(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || gotOpus1.ID != "a" {
		t.Fatalf("opus pick 1 = %v (%v), want a", gotOpus1, err)
	}
	gotOpus2, err := selector.Pick(t.Context(), "claude", "claude-opus-5-5", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || gotOpus2.ID != "b" {
		t.Fatalf("opus pick 2 = %v (%v), want b", gotOpus2, err)
	}
}

func TestHeadroomFirstCodexWindowsAndExpiry(t *testing.T) {
	now := time.Now()
	resetShort := unixStr(now.Add(2 * time.Hour))
	resetWeek := unixStr(now.Add(72 * time.Hour))

	shortTight := codexAuthWithQuota("a-short-tight", now, map[string]string{
		"X-Codex-Primary-Used-Percent":   "82",
		"X-Codex-Primary-Window-Minutes": "300",
		"X-Codex-Primary-Reset-At":       resetShort,
	})
	weekTight := codexAuthWithQuota("b-week-tight", now, map[string]string{
		"X-Codex-Primary-Used-Percent":   "91",
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       resetWeek,
	})
	exhausted := codexAuthWithQuota("c-exhausted", now, map[string]string{
		"X-Codex-Primary-Used-Percent":   "100",
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       resetWeek,
	})
	comfy := codexAuthWithQuota("d-comfy", now, map[string]string{
		"X-Codex-Primary-Used-Percent":   "40",
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       resetWeek,
	})

	selector := &HeadroomFirstSelector{}
	got, err := selector.Pick(t.Context(), "codex", "gpt-6.1-sol", cliproxyexecutor.Options{}, []*Auth{shortTight, weekTight, exhausted, comfy})
	if err != nil || got.ID != "d-comfy" {
		t.Fatalf("codex pick = %v (%v), want d-comfy", got, err)
	}

	// Expired exhausted window recovers to comfortable.
	recovered := codexAuthWithQuota("c-recovered", now, map[string]string{
		"X-Codex-Primary-Used-Percent":   "100",
		"X-Codex-Primary-Window-Minutes": "10080",
		"X-Codex-Primary-Reset-At":       unixStr(now.Add(-time.Minute)),
	})
	gotRec, err := selector.Pick(t.Context(), "codex", "gpt-6.1-sol", cliproxyexecutor.Options{}, []*Auth{shortTight, recovered})
	if err != nil || gotRec.ID != "c-recovered" {
		t.Fatalf("codex recovered pick = %v (%v), want c-recovered", gotRec, err)
	}
}

func TestHeadroomFirstNewerSharedFableReadingSupersedesOlderModelReading(t *testing.T) {
	now := time.Now()
	reset7d := unixStr(now.Add(72 * time.Hour))

	// Account a has an older 95% 7d_oi reading under claude-fable-5-1, but a
	// newer 20% 7d_oi reading under claude-fable-5-2 (e.g. after a plan upgrade).
	a := claudeAuthWithQuota("a", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.10",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)
	oldState := &ModelState{}
	oldState.Quota.ObserveResponseHeadersForProvider("claude", http.Header{
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"0.95"},
		"Anthropic-Ratelimit-Unified-7d_oi-Reset":       {reset7d},
	}, now.Add(-10*time.Minute))
	newState := &ModelState{}
	newState.Quota.ObserveResponseHeadersForProvider("claude", http.Header{
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": {"0.20"},
		"Anthropic-Ratelimit-Unified-7d_oi-Reset":       {reset7d},
	}, now)
	a.ModelStates = map[string]*ModelState{
		"claude-fable-5-1": oldState,
		"claude-fable-5-2": newState,
	}

	b := claudeAuthWithQuota("b", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.95",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-fable-5-1": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.95",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})

	selector := &HeadroomFirstSelector{}
	got, err := selector.Pick(t.Context(), "claude", "claude-fable-5-1", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || got.ID != "a" {
		t.Fatalf("pick = %v (%v), want a (newer 20%% 7d_oi must not be overridden by older 95%%)", got, err)
	}
}

func TestHeadroomFirstManagerPreservesResolvedModel(t *testing.T) {
	for _, affinity := range []bool{false, true} {
		t.Run(strconv.FormatBool(affinity), func(t *testing.T) {
			var selector Selector = &HeadroomFirstSelector{}
			if affinity {
				// Deliberately leave funding-order unset to verify resolved model
				// propagation works independently of funding-order.
				sticky := NewSessionAffinitySelector(selector)
				t.Cleanup(sticky.Stop)
				selector = sticky
			}
			manager := NewManager(nil, selector, nil)
			executor := &selectedCapabilityCaptureExecutor{provider: "claude"}
			manager.RegisterExecutor(executor)
			manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
				"claude": {{Name: "claude-fable-5-2", Alias: "smart", Fork: true}},
			})
			now := time.Now()
			reset7d := unixStr(now.Add(72 * time.Hour))

			// a is tight (95% Fable under upstream model claude-fable-5-2).
			a := claudeAuthWithQuota("headroom-alias-a", now, map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.48",
				"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
			}, map[string]map[string]string{
				"claude-fable-5-2": {
					"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.95",
					"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
				},
			})
			// b is comfortable (20% Fable under upstream model claude-fable-5-2),
			// and carries a stale cooldown under the alias name "smart" which
			// must not be rechecked by the selector.
			b := claudeAuthWithQuota("headroom-alias-b", now, map[string]string{
				"Anthropic-Ratelimit-Unified-7d-Utilization": "0.10",
				"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
			}, map[string]map[string]string{
				"claude-fable-5-2": {
					"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.20",
					"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
				},
			})
			b.ModelStates["smart"] = &ModelState{
				Unavailable: true, NextRetryAfter: now.Add(time.Hour), Quota: QuotaState{Exceeded: true},
			}

			for _, auth := range []*Auth{a, b} {
				if _, errRegister := manager.Register(t.Context(), auth); errRegister != nil {
					t.Fatal(errRegister)
				}
				registry.GetGlobalRegistry().RegisterClient(auth.ID, "claude", []*registry.ModelInfo{{ID: "smart"}, {ID: "claude-fable-5-2"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			}

			got, errPick := manager.SelectAuth(t.Context(), "claude", "smart", cliproxyexecutor.Options{})
			if errPick != nil || got == nil || got.ID != b.ID {
				t.Fatalf("manager pick=%v error=%v, want %s", got, errPick, b.ID)
			}
			_, errExecute := manager.Execute(t.Context(), []string{"claude"}, cliproxyexecutor.Request{Model: "smart"}, cliproxyexecutor.Options{})
			if errExecute != nil {
				t.Fatal(errExecute)
			}
			if len(executor.requests) != 1 || executor.requests[0].Model != "claude-fable-5-2" {
				t.Fatalf("upstream requests = %v, want claude-fable-5-2", executor.requests)
			}
		})
	}
}

func TestHeadroomFirstFableClassificationIsPerCredential(t *testing.T) {
	now := time.Now()
	reset7d := unixStr(now.Add(72 * time.Hour))

	// Credential a resolves the route to Fable (comfortable, Tier 1).
	a := claudeAuthWithQuota("a-fable", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.20",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "0.20",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})
	a.fundingStateModel = "claude-fable-5-2"

	// Credential b resolves the same route to Sonnet (50% 7d, 100% Fable -> Tier 0
	// protected overflow). Neither credential a's Fable mapping nor a public alias
	// containing "fable" may misclassify b as Fable.
	b := claudeAuthWithQuota("b-sonnet", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.50",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-fable-5-2": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})
	b.fundingStateModel = "claude-sonnet-5-5"

	selector := &HeadroomFirstSelector{}
	got, err := selector.Pick(t.Context(), "claude", "fable-routed-alias", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || got.ID != "b-sonnet" {
		t.Fatalf("pick = %v (%v), want b-sonnet (Tier 0 protected overflow)", got, err)
	}
}

func TestHeadroomFirstSonnetWithShared7dOIStaysProtectedOverflowAndAllowedRecovers(t *testing.T) {
	now := time.Now()
	reset7d := unixStr(now.Add(72 * time.Hour))

	// Credential a has 100% 7d_oi recorded directly under the claude-sonnet-5-5
	// model state (mirroring MarkResult copying response headers to model state).
	// Sonnet must classify as Tier 0 (protected overflow), NOT exhausted.
	a := claudeAuthWithQuota("a-sonnet-overflow", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.50",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, map[string]map[string]string{
		"claude-sonnet-5-5": {
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
			"Anthropic-Ratelimit-Unified-7d_oi-Reset":       reset7d,
		},
	})
	b := claudeAuthWithQuota("b-comfy", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.20",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)

	selector := &HeadroomFirstSelector{}
	got, err := selector.Pick(t.Context(), "claude", "claude-sonnet-5-5", cliproxyexecutor.Options{}, []*Auth{a, b})
	if err != nil || got.ID != "a-sonnet-overflow" {
		t.Fatalf("sonnet pick = %v (%v), want a-sonnet-overflow", got, err)
	}

	// A newer allowed response without a utilization header must supersede an
	// older rejected reading retained under another model state.
	recovered := claudeAuthWithQuota("c-recovered", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Status": "allowed",
		"Anthropic-Ratelimit-Unified-7d-Reset":  reset7d,
	}, nil)
	staleRejected := &ModelState{}
	staleRejected.Quota.ObserveResponseHeadersForProvider("claude", http.Header{
		"Anthropic-Ratelimit-Unified-7d-Status":      {"rejected"},
		"Anthropic-Ratelimit-Unified-7d-Utilization": {"1.0"},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {reset7d},
	}, now.Add(-10*time.Minute))
	recovered.ModelStates = map[string]*ModelState{"claude-opus-5-5": staleRejected}

	tight := claudeAuthWithQuota("d-tight", now, map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.95",
		"Anthropic-Ratelimit-Unified-7d-Reset":       reset7d,
	}, nil)
	gotRec, err := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{}, []*Auth{recovered, tight})
	if err != nil || gotRec.ID != "c-recovered" {
		t.Fatalf("recovered pick = %v (%v), want c-recovered", gotRec, err)
	}
}
