package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	claudeFundingFable = "claude-fable-5-2"
	claudeFundingOpus  = "claude-opus-5-5"
	claudeFundingHaiku = "claude-haiku-5-5"
)

var claudeFundingOrder = FundingOrder{FundingAllowance, FundingAPICredit, FundingUsageCredit}

// claudeUnifiedHeaders builds a Claude subscription's rate-limit headers from
// the part of each name after "anthropic-ratelimit-unified-". An empty value
// leaves the header out.
func claudeUnifiedHeaders(fields ...map[string]string) http.Header {
	headers := http.Header{}
	for _, group := range fields {
		for name, value := range group {
			if value == "" {
				headers.Del("anthropic-ratelimit-unified-" + name)
				continue
			}
			headers.Set("anthropic-ratelimit-unified-"+name, value)
		}
	}
	return headers
}

func unixSeconds(at time.Time) string { return strconv.FormatInt(at.Unix(), 10) }

// claudeInsidePlan is a response paid by the plan, with extra usage switched on
// but not needed.
func claudeInsidePlan(reset time.Time) map[string]string {
	return map[string]string{
		"status": "allowed", "7d-status": "allowed", "7d-utilization": "0.4", "7d-reset": unixSeconds(reset),
		"overage-status": "allowed", "representative-claim": "seven_day",
	}
}

// claudeOnExtraUsage is a response Anthropic answered from extra usage because
// the named plan window is exhausted until reset.
func claudeOnExtraUsage(window string, reset time.Time) map[string]string {
	return map[string]string{
		"status": "rejected", window + "-status": "rejected", window + "-utilization": "1.0",
		window + "-reset": unixSeconds(reset), "overage-status": "allowed", "reset": unixSeconds(reset),
	}
}

// claudeAnswered records headers as the latest response of model on auth, the
// way the manager does: on the account and on the model.
func claudeAnswered(auth *Auth, model string, at time.Time, fields ...map[string]string) {
	headers := claudeUnifiedHeaders(fields...)
	auth.Quota.ObserveResponseHeadersForProvider("claude", headers, at)
	if auth.ModelStates == nil {
		auth.ModelStates = map[string]*ModelState{}
	}
	if auth.ModelStates[model] == nil {
		auth.ModelStates[model] = &ModelState{}
	}
	auth.ModelStates[model].Quota.ObserveResponseHeadersForProvider("claude", headers, at)
}

func claudeSubscription(id string) *Auth {
	return &Auth{ID: id, Provider: "claude", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
}

// One response, read for the model that gave it.
func TestFundingClassOfClaudeExtraUsage(t *testing.T) {
	now := time.Now()
	ahead := now.Add(48 * time.Hour)
	soon, later := now.Add(time.Hour), now.Add(2*time.Hour)
	extra := claudeOnExtraUsage("7d", ahead)
	unmarked := map[string]string{"status": "rejected", "overage-status": "allowed"}
	for _, tc := range []struct {
		name   string
		fields []map[string]string
		at     time.Time
		want   FundingClass
	}{
		{"inside the plan with extra usage switched on", []map[string]string{claudeInsidePlan(ahead)}, now, FundingAllowance},
		{"plan exhausted and answered from extra usage", []map[string]string{extra}, later, FundingUsageCredit},
		{"extra usage near its own cap", []map[string]string{extra, {"overage-status": "allowed_warning"}}, later, FundingUsageCredit},
		{"plan exhausted and extra usage refused is left to cooldowns", []map[string]string{extra, {"overage-status": "rejected"}}, now, FundingAllowance},
		{"plan exhausted with no extra usage status is left to cooldowns", []map[string]string{extra, {"overage-status": ""}}, now, FundingAllowance},
		{"after the exhausted window resets", []map[string]string{extra}, ahead.Add(time.Minute), FundingAllowance},
		{"the model's included allowance is exhausted", []map[string]string{claudeOnExtraUsage("7d_oi", ahead)}, later, FundingUsageCredit},
		{"the model's included allowance has reset", []map[string]string{claudeOnExtraUsage("7d_oi", ahead)}, ahead.Add(time.Minute), FundingAllowance},
		{"two exhausted windows hold until the later reset", []map[string]string{extra, {"5h-status": "rejected", "5h-reset": unixSeconds(soon)}}, later, FundingUsageCredit},
		{"a window that is not exhausted does not extend the hold", []map[string]string{claudeOnExtraUsage("5h", soon), {"7d-status": "allowed", "7d-reset": unixSeconds(ahead)}}, later, FundingAllowance},
		{"that same window before it resets", []map[string]string{claudeOnExtraUsage("5h", soon), {"7d-status": "allowed", "7d-reset": unixSeconds(ahead)}}, now.Add(30 * time.Minute), FundingUsageCredit},
		{"extra usage in use, held to the reset of the window the response names", []map[string]string{claudeInsidePlan(ahead), {"overage-in-use": "true"}}, later, FundingUsageCredit},
		{"extra usage in use, after that reset", []map[string]string{claudeInsidePlan(ahead), {"overage-in-use": "true"}}, ahead.Add(time.Minute), FundingAllowance},
		{"no exhausted window, held to the named model window", []map[string]string{unmarked, {"representative-claim": "seven_day_overage_included", "7d_oi-reset": unixSeconds(ahead), "reset": unixSeconds(soon)}}, later, FundingUsageCredit},
		{"no exhausted window or claim, held to the overall reset", []map[string]string{unmarked, {"reset": unixSeconds(ahead)}}, later, FundingUsageCredit},
		{"no exhausted window or claim, after the overall reset", []map[string]string{unmarked, {"reset": unixSeconds(ahead)}}, ahead.Add(time.Minute), FundingAllowance},
		{"no window at all is held briefly", []map[string]string{unmarked}, now.Add(usageCreditHold - time.Minute), FundingUsageCredit},
		{"no window at all expires", []map[string]string{unmarked}, now.Add(usageCreditHold + time.Minute), FundingAllowance},
		{"a reset beyond a week is trusted inside the week", []map[string]string{claudeOnExtraUsage("7d", now.Add(30*24*time.Hour))}, now.Add(6 * 24 * time.Hour), FundingUsageCredit},
		{"a reset beyond a week is bounded", []map[string]string{claudeOnExtraUsage("7d", now.Add(30*24*time.Hour))}, now.Add(8 * 24 * time.Hour), FundingAllowance},
		{"an RFC 3339 reset is read", []map[string]string{extra, {"7d-reset": ahead.UTC().Format(time.RFC3339)}}, later, FundingUsageCredit},
		{"an RFC 3339 reset ends the reading", []map[string]string{extra, {"7d-reset": ahead.UTC().Format(time.RFC3339)}}, ahead.Add(time.Minute), FundingAllowance},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := claudeSubscription("a")
			claudeAnswered(auth, claudeFundingOpus, now, tc.fields...)
			if got := fundingClassOf(auth, claudeFundingOpus, tc.at); got != tc.want {
				t.Fatalf("class = %s, want %s", got, tc.want)
			}
			// A thinking suffix names the same model.
			if got := fundingClassOf(auth, claudeFundingOpus+"(high)", tc.at); got != tc.want {
				t.Fatalf("class with a thinking suffix = %s, want %s", got, tc.want)
			}
		})
	}
}

// The 5-hour and weekly windows are shared by every model. Other windows
// belong to the model whose response reported them.
func TestFundingClassOfClaudeAcrossModels(t *testing.T) {
	now := time.Now()
	ahead := now.Add(48 * time.Hour)
	at := now.Add(time.Hour)
	expect := func(t *testing.T, auth *Auth, model string, want FundingClass) {
		t.Helper()
		if got := fundingClassOf(auth, model, at); got != want {
			t.Fatalf("%s is %s, want %s", model, got, want)
		}
	}
	t.Run("a model's own allowance running out stays with that model", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingOpus, now, claudeInsidePlan(ahead))
		claudeAnswered(auth, claudeFundingFable, now.Add(time.Minute), claudeOnExtraUsage("7d_oi", ahead))
		expect(t, auth, claudeFundingFable, FundingUsageCredit)
		expect(t, auth, claudeFundingOpus, FundingAllowance)
		// Haiku has not answered. The account's latest response is Fable's.
		expect(t, auth, claudeFundingHaiku, FundingAllowance)
	})
	t.Run("a named model window without an exhausted one stays with that model", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingFable, now, map[string]string{
			"status": "allowed", "overage-status": "allowed", "overage-in-use": "true",
			"representative-claim": "seven_day_overage_included", "7d_oi-reset": unixSeconds(ahead),
		})
		expect(t, auth, claudeFundingFable, FundingUsageCredit)
		expect(t, auth, claudeFundingOpus, FundingAllowance)
	})
	t.Run("a shared window running out reaches every model", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingOpus, now, claudeInsidePlan(ahead))
		claudeAnswered(auth, claudeFundingFable, now.Add(time.Minute), claudeOnExtraUsage("7d", ahead))
		expect(t, auth, claudeFundingFable, FundingUsageCredit)
		// Opus last answered inside the plan, before the weekly window ran out.
		expect(t, auth, claudeFundingOpus, FundingUsageCredit)
		expect(t, auth, claudeFundingHaiku, FundingUsageCredit)
	})
	t.Run("a shared window recovering reaches a model that was steered away", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingFable, now, claudeOnExtraUsage("7d", ahead))
		expect(t, auth, claudeFundingFable, FundingUsageCredit)
		// Fable now goes elsewhere and cannot refresh its own reading. Opus
		// answers inside the plan after a reset.
		claudeAnswered(auth, claudeFundingOpus, now.Add(time.Minute), claudeInsidePlan(ahead))
		expect(t, auth, claudeFundingFable, FundingAllowance)
		expect(t, auth, claudeFundingOpus, FundingAllowance)
	})
	t.Run("a recovered shared window does not clear a model's own exhausted allowance", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingFable, now, claudeOnExtraUsage("7d_oi", ahead))
		claudeAnswered(auth, claudeFundingOpus, now.Add(time.Minute), claudeInsidePlan(ahead))
		expect(t, auth, claudeFundingFable, FundingUsageCredit)
	})
	t.Run("the model's next response clears its own reading", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingFable, now, claudeOnExtraUsage("7d_oi", ahead))
		claudeAnswered(auth, claudeFundingFable, now.Add(time.Minute), claudeInsidePlan(ahead))
		expect(t, auth, claudeFundingFable, FundingAllowance)
	})
	t.Run("the manager's model key is used when it differs from the route", func(t *testing.T) {
		auth := claudeSubscription("a")
		claudeAnswered(auth, claudeFundingFable, now, claudeOnExtraUsage("7d_oi", ahead))
		expect(t, auth, "fable", FundingAllowance)
		auth.fundingStateModel = claudeFundingFable
		expect(t, auth, "fable", FundingUsageCredit)
	})
}

func TestFundingOrderPrefersAPICreditOverClaudeExtraUsage(t *testing.T) {
	now := time.Now()
	ahead := now.Add(48 * time.Hour)
	subscription := claudeSubscription("subscription")
	subscription.Attributes["priority"] = "100"
	claudeAnswered(subscription, claudeFundingOpus, now, claudeInsidePlan(ahead))
	claudeAnswered(subscription, claudeFundingFable, now, claudeOnExtraUsage("7d_oi", ahead))
	apiKey := &Auth{ID: "key", Provider: "claude", Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey, "priority": "0"}}
	for _, tc := range []struct {
		name  string
		order FundingOrder
		model string
		auths []*Auth
		want  string
	}{
		{"the model on extra usage goes to API credit", claudeFundingOrder, claudeFundingFable, []*Auth{subscription, apiKey}, "key"},
		{"a model inside the plan stays on the subscription", claudeFundingOrder, claudeFundingOpus, []*Auth{subscription, apiKey}, "subscription"},
		{"a model that has not answered stays on the subscription", claudeFundingOrder, claudeFundingHaiku, []*Auth{subscription, apiKey}, "subscription"},
		{"extra usage is still used when nothing else can serve", claudeFundingOrder, claudeFundingFable, []*Auth{subscription}, "subscription"},
		{"extra usage ahead of API credit when configured", FundingOrder{FundingAllowance, FundingUsageCredit, FundingAPICredit}, claudeFundingFable, []*Auth{subscription, apiKey}, "subscription"},
		{"without an order priority decides", nil, claudeFundingFable, []*Auth{subscription, apiKey}, "subscription"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			picked, err := fundingTestSelector(t, tc.order, "").Pick(context.Background(), "claude", tc.model, cliproxyexecutor.Options{}, tc.auths)
			if err != nil || picked == nil || picked.ID != tc.want {
				t.Fatalf("picked %v, error %v, want %s", picked, err, tc.want)
			}
		})
	}
}

func TestFundingOrderMovesBoundClaudeSessionOffExtraUsage(t *testing.T) {
	now := time.Now()
	ahead := now.Add(48 * time.Hour)
	apiKey := &Auth{ID: "key", Provider: "claude", Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}}
	for _, tc := range []struct {
		name string
		opts cliproxyexecutor.Options
	}{
		{"session named by a header", fundingSessionOptions(`{"messages":[{"role":"user","content":"continue"}]}`)},
		{"session recognised by its history", cliproxyexecutor.Options{
			SourceFormat:    sdktranslator.FormatClaude,
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"continue my session"}]}`),
			Metadata:        map[string]any{cliproxyexecutor.CallerScopeMetadataKey: "caller"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subscription := claudeSubscription("subscription")
			claudeAnswered(subscription, claudeFundingFable, now, claudeInsidePlan(ahead))
			selector := fundingTestSelector(t, claudeFundingOrder, SessionAffinityRebindOnQuota)
			expect := func(step, want string) {
				t.Helper()
				picked, err := selector.Pick(context.Background(), "claude", claudeFundingFable, tc.opts, []*Auth{subscription, apiKey})
				if err != nil || picked == nil || picked.ID != want {
					t.Fatalf("%s: picked %v, error %v, want %s", step, picked, err, want)
				}
			}
			expect("the plan binds first", "subscription")
			claudeAnswered(subscription, claudeFundingFable, now, claudeOnExtraUsage("7d_oi", ahead))
			expect("the session leaves extra usage for API credit", "key")
			claudeAnswered(subscription, claudeFundingFable, now, claudeInsidePlan(ahead))
			expect("the session returns once the plan pays again", "subscription")
		})
	}
}

// claudeFundingManager registers a subscription and an API key that both serve
// models, and returns helpers to pick for a session and to record a response
// from the subscription.
func claudeFundingManager(t *testing.T, manager *Manager, models ...string) (subscription, apiKey *Auth, pick func(step, session, model, want string), answered func(model string, fields map[string]string)) {
	t.Helper()
	manager.SetSelector(fundingTestSelector(t, claudeFundingOrder, ""))
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	subscription = claudeSubscription(t.Name() + "-subscription")
	apiKey = &Auth{ID: t.Name() + "-key", Provider: "claude", Attributes: map[string]string{AttributeAuthKind: AuthKindAPIKey}}
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	for _, account := range []*Auth{subscription, apiKey} {
		account.Status = StatusActive
		if _, err := manager.Register(WithSkipPersist(t.Context()), account); err != nil {
			t.Fatal(err)
		}
		registry.GetGlobalRegistry().RegisterClient(account.ID, "claude", infos)
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(account.ID) })
	}
	pick = func(step, session, model, want string) {
		t.Helper()
		opts := cliproxyexecutor.Options{
			Headers:         http.Header{"X-Claude-Code-Session-Id": []string{session}},
			OriginalRequest: []byte(`{"messages":[{"role":"user","content":"continue"}]}`),
			Metadata:        map[string]any{},
		}
		got, _, err := manager.pickNext(t.Context(), "claude", model, opts, nil)
		if err != nil || got == nil || got.ID != want {
			t.Fatalf("%s: picked %v, error %v, want %s", step, got, err, want)
		}
	}
	answered = func(model string, fields map[string]string) {
		t.Helper()
		ctx := internallogging.WithResponseHeadersHolder(t.Context())
		internallogging.SetResponseHeaders(ctx, claudeUnifiedHeaders(fields))
		manager.MarkResult(ctx, Result{AuthID: subscription.ID, Provider: "claude", Model: model, Success: true})
	}
	return subscription, apiKey, pick, answered
}

// From real response headers to routing: the subscription answers a request
// from extra usage, the manager records that against the model, and only that
// model moves to API credit.
func TestManagerFundingOrderFollowsClaudeResponseHeaders(t *testing.T) {
	ahead := time.Now().Add(48 * time.Hour)
	fable, opus := t.Name()+"-fable", t.Name()+"-opus"
	subscription, apiKey, pick, answered := claudeFundingManager(t, NewManager(nil, nil, nil), fable, opus)

	pick("the plan is preferred to API credit", "fable", fable, subscription.ID)
	pick("the plan is preferred to API credit", "opus", opus, subscription.ID)

	answered(fable, claudeOnExtraUsage("7d_oi", ahead))
	pick("the bound session leaves extra usage", "fable", fable, apiKey.ID)
	pick("a new session for that model avoids it", "fable-2", fable, apiKey.ID)
	pick("another model's bound session stays on the plan", "opus", opus, subscription.ID)
	pick("another model's new session uses the plan", "opus-2", opus, subscription.ID)

	answered(opus, claudeInsidePlan(ahead))
	pick("the other model's answer does not bring the first one back", "fable-3", fable, apiKey.ID)

	answered(opus, claudeOnExtraUsage("7d", ahead))
	pick("the weekly window running out moves every model", "opus", opus, apiKey.ID)
	pick("the weekly window running out moves every model", "fable-4", fable, apiKey.ID)
}

// A client can ask for a model by an alias. Quota state is kept under the
// model the credential is really asked for, which the selector is not told.
func TestManagerFundingOrderReadsClaudeStateThroughAnAlias(t *testing.T) {
	ahead := time.Now().Add(48 * time.Hour)
	alias, target := t.Name()+"-alias", t.Name()+"-target"
	manager := NewManager(nil, nil, nil)
	manager.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"claude": {{Name: target, Alias: alias, Fork: true}},
	})
	subscription, apiKey, pick, answered := claudeFundingManager(t, manager, alias, target)

	pick("the plan is preferred to API credit", "first", alias, subscription.ID)
	answered(target, claudeOnExtraUsage("7d_oi", ahead))
	pick("the bound session leaves extra usage", "first", alias, apiKey.ID)
	pick("a new session avoids it", "second", alias, apiKey.ID)
	answered(target, claudeInsidePlan(ahead))
	pick("the session returns once the plan pays again", "first", alias, subscription.ID)
}
