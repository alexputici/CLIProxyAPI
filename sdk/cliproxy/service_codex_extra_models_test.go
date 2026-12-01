package cliproxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	management "github.com/router-for-me/CLIProxyAPI/v8/internal/api/handlers/management"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/watcher/synthesizer"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A model named in one Codex sign-in's "extra_models" is offered by that
// sign-in alone, so the hub has no other account to route it to.
func TestCodexExtraModelsAreOfferedByThatCredentialOnly(t *testing.T) {
	const extra = "gpt-extra-for-one-account"
	const planModel = "gpt-6.1-sol"
	cfg := &config.Config{AuthDir: t.TempDir()}
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	sctx := &synthesizer.SynthesisContext{Config: cfg, AuthDir: cfg.AuthDir, Now: time.Now(), IDGenerator: synthesizer.NewStableIDGenerator()}
	load := func(name, raw string) *coreauth.Auth {
		t.Helper()
		auths, err := synthesizer.SynthesizeAuthFile(sctx, filepath.Join(cfg.AuthDir, name), []byte(raw))
		if err != nil || len(auths) != 1 {
			t.Fatalf("synthesis: %v, count=%d", err, len(auths))
		}
		return auths[0]
	}
	hook := service.runtimeAuthSyncHook()
	sync := func(auth *coreauth.Auth) {
		t.Helper()
		if err := hook(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
	}
	offers := func(auth *coreauth.Auth, model string) bool {
		for _, info := range registry.GetGlobalRegistry().GetModelsForClient(auth.ID) {
			if info.ID == model {
				return true
			}
		}
		return false
	}

	enrolled := load("enrolled.json", `{"type":"codex","extra_models":["`+extra+`"," "]}`)
	other := load("other.json", `{"type":"codex"}`)
	for _, auth := range []*coreauth.Auth{enrolled, other} {
		id := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := manager.Register(context.Background(), auth); err != nil {
			t.Fatal(err)
		}
		sync(auth)
	}
	if !offers(enrolled, extra) || offers(other, extra) {
		t.Fatalf("extra model offered by enrolled=%v other=%v, want true and false", offers(enrolled, extra), offers(other, extra))
	}
	if !offers(enrolled, planModel) || !offers(other, planModel) {
		t.Fatal("the plan's own models must stay on both credentials")
	}
	if providers := util.GetProviderName(extra); len(providers) != 1 || providers[0] != "codex" {
		t.Fatalf("providers for the extra model = %v, want [codex]", providers)
	}
	// "auto" picks the newest model. A model one account alone may use is never that pick.
	if chosen := util.ResolveAutoModel("auto"); chosen == extra {
		t.Fatalf("auto resolved to the extra model %q", chosen)
	}
	// An exclusion on the other credential keeps the model off it even if it names the model too.
	denied := load("denied.json", `{"type":"codex","extra_models":["`+extra+`"],"excluded_models":["`+extra+`"]}`)
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(denied.ID) })
	if _, err := manager.Register(context.Background(), denied); err != nil {
		t.Fatal(err)
	}
	sync(denied)
	if offers(denied, extra) || !offers(denied, planModel) {
		t.Fatal("an excluded extra model must not be offered, and the plan's models must stay")
	}

	// The management call that edits a sign-in file adds and removes it without a restart.
	h := management.NewHandlerWithoutConfigFilePath(cfg, manager)
	h.SetPostAuthPersistHook(hook)
	router := gin.New()
	router.PATCH("/v8/management/credentials/fields", h.PatchAuthFileFields)
	patch := func(name, value string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"`+name+`","extra_models":`+value+`}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	for _, bad := range []string{`"` + extra + `"`, `[1]`, `{"a":1}`} {
		req := httptest.NewRequest(http.MethodPatch, "/v8/management/credentials/fields", strings.NewReader(`{"name":"enrolled.json","extra_models":`+bad+`}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Fatalf("extra_models=%s was accepted, want a refusal", bad)
		}
	}
	patch("enrolled.json", `null`)
	if offers(enrolled, extra) || len(util.GetProviderName(extra)) != 0 {
		t.Fatal("clearing extra_models must withdraw the model")
	}
	patch("enrolled.json", `["`+extra+`"]`)
	if !offers(enrolled, extra) || offers(other, extra) {
		t.Fatal("setting extra_models must offer the model on that credential only")
	}
}
