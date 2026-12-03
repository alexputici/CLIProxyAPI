package cliproxy

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

func TestHeadroomFirstRoutingBuilderAndAffinity(t *testing.T) {
	cfg := &config.Config{AuthDir: t.TempDir(), Routing: internalconfig.RoutingConfig{
		Strategy: "headroom-first", SessionAffinity: true,
	}}
	service, errBuild := NewBuilder().WithConfig(cfg).WithConfigPath(t.TempDir() + "/config.yaml").Build()
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	selector, ok := service.coreManager.Selector().(*coreauth.SessionAffinitySelector)
	if !ok {
		t.Fatalf("selector = %T, want session affinity", service.coreManager.Selector())
	}
	t.Cleanup(selector.Stop)

	now := time.Now()
	reset5h := strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10)
	reset7d := strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10)

	makeClaude := func(id, util5h string) *coreauth.Auth {
		a := &coreauth.Auth{ID: id, Provider: "claude", Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
		a.Quota.ObserveResponseHeadersForProvider("claude", http.Header{
			"Anthropic-Ratelimit-Unified-5h-Utilization": {util5h},
			"Anthropic-Ratelimit-Unified-5h-Reset":       {reset5h},
			"Anthropic-Ratelimit-Unified-7d-Utilization": {"0.20"},
			"Anthropic-Ratelimit-Unified-7d-Reset":       {reset7d},
		}, now)
		return a
	}

	a, b := makeClaude("a", "0.20"), makeClaude("b", "0.20")
	pick := func(session, want string) {
		t.Helper()
		got, errPick := selector.Pick(t.Context(), "claude", "claude-fable-5-2", cliproxyexecutor.Options{
			OriginalRequest: []byte(`{"session_id":"` + session + `"}`),
		}, []*coreauth.Auth{a, b})
		if errPick != nil || got == nil || got.ID != want {
			t.Fatalf("session %s: got %v, error %v, want %s", session, got, errPick, want)
		}
	}

	// First session binds to a.
	pick("existing", "a")
	// Now a crosses the 80% 5h soft threshold.
	a.Quota = makeClaude("a", "0.85").Quota
	// Existing session MUST keep its warm binding on a.
	pick("existing", "a")
	// Fresh sessions MUST ramp off onto b.
	pick("fresh-1", "b")
	pick("fresh-2", "b")

	// Reloading unchanged config must not drop session bindings.
	commit := service.commitConfigUpdate(cfg)
	if !service.applyConfigRuntime(t.Context(), commit, false) {
		t.Fatal("same-routing reload failed")
	}
	if service.coreManager.Selector() != selector {
		t.Fatal("same-routing reload replaced session bindings")
	}
}
