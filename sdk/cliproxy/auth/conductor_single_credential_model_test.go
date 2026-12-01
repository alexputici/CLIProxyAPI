package auth

import (
	"context"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// A model that one credential alone offers is only ever sent to that
// credential, also when it refuses the request and its own rule says to pass a
// refusal on to the next credential: there is no next one for that model.
func TestModelOfferedByOneCredentialIsNeverSentToAnother(t *testing.T) {
	const only = "gpt-offered-by-one-account"
	passOn := []internalconfig.RequestScopedErrorRule{{Status: 400, Match: []string{"flagged"}, Action: "continue"}}
	// The other credential is preferred, so it would be called first if the model filter failed.
	enrolled := &Auth{ID: "single-model-enrolled", Provider: "codex", Status: StatusActive,
		Attributes: map[string]string{"priority": "10", AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"request_scoped_errors": passOn}}
	other := &Auth{ID: "single-model-other", Provider: "codex", Status: StatusActive,
		Attributes: map[string]string{"priority": "20", AttributeAuthKind: AuthKindOAuth},
		Metadata:   map[string]any{"request_scoped_errors": passOn}}

	m := NewManager(nil, nil, nil)
	m.SetConfig(&internalconfig.Config{})
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(enrolled.ID, "codex", []*registry.ModelInfo{{ID: "gpt-shared"}, {ID: only}})
	reg.RegisterClient(other.ID, "codex", []*registry.ModelInfo{{ID: "gpt-shared"}})
	for _, a := range []*Auth{enrolled, other} {
		id := a.ID
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	var calls []string
	m.RegisterExecutor(&mockCustomErrorExecutor{identifier: "codex",
		executeFn: func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			calls = append(calls, auth.ID+" "+req.Model)
			return cliproxyexecutor.Response{}, customStatusError{code: 400, msg: `{"error":{"message":"flagged"}}`}
		}})

	if _, err := m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: only}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("want the refusal returned")
	}
	if len(calls) != 1 || calls[0] != enrolled.ID+" "+only {
		t.Fatalf("calls = %v, want one call to the enrolled credential", calls)
	}

	// Control: with the same rules, a model both offer starts on the preferred credential and is passed on.
	calls = nil
	_, _ = m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-shared"}, cliproxyexecutor.Options{})
	if len(calls) != 2 || calls[0] != other.ID+" gpt-shared" || calls[1] != enrolled.ID+" gpt-shared" {
		t.Fatalf("calls = %v, want the other credential then the enrolled one", calls)
	}
}
