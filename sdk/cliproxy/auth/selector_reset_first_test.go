package auth

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func resetFirstTestAuth(id, provider string, resetIn time.Duration) *Auth {
	now := time.Now()
	auth := &Auth{ID: id, Provider: provider, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	if resetIn == 0 {
		return auth
	}
	weekly := strconv.FormatInt(now.Add(resetIn).Unix(), 10)
	auth.Quota.ObservedAt = now
	if provider == "codex" {
		auth.Quota.Signals = map[string]string{
			"X-Codex-Primary-Used-Percent":     "10",
			"X-Codex-Primary-Window-Minutes":   "10080",
			"X-Codex-Primary-Reset-At":         weekly,
			"X-Codex-Secondary-Used-Percent":   "10",
			"X-Codex-Secondary-Window-Minutes": "300",
			"X-Codex-Secondary-Reset-At":       strconv.FormatInt(now.Add(time.Hour).Unix(), 10),
		}
		return auth
	}
	auth.Quota.Signals = map[string]string{
		"Anthropic-Ratelimit-Unified-5h-Utilization": "0.9",
		"Anthropic-Ratelimit-Unified-5h-Reset":       strconv.FormatInt(now.Add(time.Hour).Unix(), 10),
		"Anthropic-Ratelimit-Unified-7d-Utilization": "0.1",
		"Anthropic-Ratelimit-Unified-7d-Reset":       weekly,
	}
	return auth
}

// Both selection paths must agree: the scheduler serves plain reset-first, while
// session affinity calls the selector for every new conversation.
func TestResetFirstSelection(t *testing.T) {
	const day = 24 * time.Hour
	apiKey := &Auth{ID: "key", Provider: "claude", Attributes: map[string]string{AttributeAPIKey: "k"}}
	disabled := resetFirstTestAuth("disabled", "claude", time.Hour)
	disabled.Disabled = true
	tests := []struct {
		name  string
		auths []*Auth
		want  []string
	}{
		{"weekly reset beats id order", []*Auth{resetFirstTestAuth("a", "claude", 4*day), resetFirstTestAuth("b", "claude", day)}, []string{"b", "b"}},
		{"codex windows in either order", []*Auth{resetFirstTestAuth("a", "codex", 4*day), resetFirstTestAuth("b", "codex", day)}, []string{"b", "b"}},
		{"unobserved is probed", []*Auth{resetFirstTestAuth("a", "claude", day), resetFirstTestAuth("b", "claude", 0)}, []string{"b"}},
		{"expired is probed", []*Auth{resetFirstTestAuth("a", "claude", day), resetFirstTestAuth("b", "claude", -time.Hour)}, []string{"b"}},
		{"api key is last", []*Auth{apiKey, resetFirstTestAuth("sub", "claude", 4*day)}, []string{"sub", "sub"}},
		{"unavailable is skipped", []*Auth{disabled, resetFirstTestAuth("b", "claude", day)}, []string{"b"}},
		{"ties rotate", []*Auth{resetFirstTestAuth("a", "kimi", 0), resetFirstTestAuth("b", "kimi", 0)}, []string{"a", "b", "a"}},
		{"mixed providers", []*Auth{resetFirstTestAuth("a", "claude", 4*day), resetFirstTestAuth("b", "codex", day)}, []string{"b", "b"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			const model = "reset-first-model"
			manager := NewManager(nil, &ResetFirstSelector{}, nil)
			selector := &ResetFirstSelector{}
			var providers []string
			for _, auth := range test.auths {
				manager.RegisterExecutor(schedulerTestExecutor{provider: auth.Provider})
				registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
				if _, err := manager.Register(WithSkipPersist(t.Context()), auth); err != nil {
					t.Fatal(err)
				}
				providers = append(providers, auth.Provider)
			}
			for i, want := range test.want {
				got, _, err := manager.scheduler.pickMixed(t.Context(), providers, model, cliproxyexecutor.Options{}, nil)
				if err != nil || got.ID != want {
					t.Fatalf("scheduler pick %d = %v, %v; want %s", i, got, err, want)
				}
				got, err = selector.Pick(t.Context(), "mixed", model, cliproxyexecutor.Options{}, test.auths)
				if err != nil || got.ID != want {
					t.Fatalf("selector pick %d = %v, %v; want %s", i, got, err, want)
				}
			}
		})
	}
}

// A subscription whose responses carry no quota headers must not stay first,
// whether it never reported a window or its last reported one expired.
func TestResetFirstStopsProbingSilentCredential(t *testing.T) {
	for name, resetIn := range map[string]time.Duration{"never reported": 0, "expired": -2 * time.Hour} {
		t.Run(name, func(t *testing.T) { testResetFirstSilentCredential(t, resetIn) })
	}
}

func testResetFirstSilentCredential(t *testing.T, resetIn time.Duration) {
	const model = "reset-first-silent-model"
	manager := NewManager(nil, &ResetFirstSelector{}, nil)
	manager.RegisterExecutor(schedulerTestExecutor{provider: "claude"})
	for _, auth := range []*Auth{resetFirstTestAuth("known", "claude", 24*time.Hour), resetFirstTestAuth("silent", "claude", resetIn)} {
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
		if _, err := manager.Register(WithSkipPersist(t.Context()), auth); err != nil {
			t.Fatal(err)
		}
	}
	for i, want := range []string{"silent", "known"} {
		got, err := manager.scheduler.pickSingle(t.Context(), "claude", model, cliproxyexecutor.Options{}, nil)
		if err != nil || got.ID != want {
			t.Fatalf("pick %d = %v, %v; want %s", i, got, err, want)
		}
		manager.MarkResult(WithSkipPersist(t.Context()), Result{AuthID: got.ID, Provider: "claude", Model: model, Success: true, CompletedResponse: true})
	}
}

// Prompt caches are per account, so a running conversation must not follow a
// sooner reset; only new conversations do.
func TestResetFirstKeepsConversationOnItsAccount(t *testing.T) {
	const day = 24 * time.Hour
	selector := NewSessionAffinitySelector(&ResetFirstSelector{})
	defer selector.Stop()
	first := resetFirstTestAuth("a", "claude", 2*day)
	later := resetFirstTestAuth("b", "claude", 4*day)
	pick := func(session string, auths ...*Auth) string {
		t.Helper()
		opts := cliproxyexecutor.Options{Headers: http.Header{"X-Session-Id": []string{session}}}
		auth, err := selector.Pick(context.Background(), "claude", "reset-first-affinity", opts, auths)
		if err != nil {
			t.Fatal(err)
		}
		return auth.ID
	}
	if got := pick("one", first, later); got != "a" {
		t.Fatalf("first pick = %s, want a", got)
	}
	sooner := resetFirstTestAuth("b", "claude", day)
	if got := pick("one", first, sooner); got != "a" {
		t.Fatalf("running conversation moved to %s", got)
	}
	if got := pick("two", first, sooner); got != "b" {
		t.Fatalf("new conversation = %s, want b", got)
	}
}
