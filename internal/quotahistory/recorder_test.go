package quotahistory

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func claudeAuth(used string, observedAt time.Time) *coreauth.Auth {
	return &coreauth.Auth{ID: "claude-a", Provider: "claude", Quota: coreauth.QuotaState{
		ObservedAt: observedAt,
		Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-7d-Utilization": used,
			"Anthropic-Ratelimit-Unified-7d-Reset":       strconv.FormatInt(observedAt.Add(48*time.Hour).Unix(), 10),
		},
	}}
}

func TestRecorderKeepsHistoryAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	recorder := &Recorder{}
	if err := recorder.open(dir, now); err != nil {
		t.Fatal(err)
	}
	first := claudeAuth("0.25", now)
	for _, step := range []struct {
		auth *coreauth.Auth
		at   time.Time
		want int
	}{
		{first, now, 1},
		{first, now.Add(time.Minute), 1}, // the same observation is stored once
		{claudeAuth("0.5", now.Add(2*time.Minute)), now.Add(2 * time.Minute), 2},
	} {
		if err := recorder.record([]*coreauth.Auth{step.auth, {ID: "k", Provider: "kimi"}}, step.at); err != nil {
			t.Fatal(err)
		}
		if got := len(recorder.Since(time.Time{})); got != step.want {
			t.Fatalf("samples = %d, want %d", got, step.want)
		}
	}

	path := filepath.Join(dir, fileName)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(`{"at":18`); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}

	restarted := &Recorder{}
	if err = restarted.open(dir, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	samples := restarted.Since(now.Add(time.Minute))
	if len(samples) != 1 || samples[0].Windows[0].UsedPercent != 50 || samples[0].Windows[0].Name != "7d" {
		t.Fatalf("restored samples = %+v", samples)
	}

	// A sample written after the truncated line must survive the next restart.
	later := now.Add(2 * time.Hour)
	if err = restarted.record([]*coreauth.Auth{claudeAuth("0.75", later)}, later); err != nil {
		t.Fatal(err)
	}
	restarted = &Recorder{}
	if err = restarted.open(dir, later); err != nil {
		t.Fatal(err)
	}
	if got := len(restarted.Since(later)); got != 1 {
		t.Fatalf("samples after truncated line = %d, want 1", got)
	}

	if err = restarted.open(dir, now.Add(retention+time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got := len(restarted.Since(time.Time{})); got != 2 {
		t.Fatalf("samples after pruning = %d, want 2", got)
	}
}

func TestRecorderStoresFableWindow(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	recorder := &Recorder{}
	if err := recorder.open(t.TempDir(), now); err != nil {
		t.Fatal(err)
	}
	auth := claudeAuth("0.25", now)
	auth.Quota.Signals["Anthropic-Ratelimit-Unified-7d_oi-Utilization"] = "0.4"
	auth.Quota.Signals["Anthropic-Ratelimit-Unified-7d_oi-Reset"] = strconv.FormatInt(now.Add(72*time.Hour).Unix(), 10)
	if err := recorder.record([]*coreauth.Auth{auth}, now); err != nil {
		t.Fatal(err)
	}
	windows := recorder.Since(time.Time{})[0].Windows
	if len(windows) != 2 || windows[1].Name != "7d_oi" || windows[1].UsedPercent != 40 || windows[1].LengthSeconds != 7*24*3600 {
		t.Fatalf("windows = %+v", windows)
	}
}
