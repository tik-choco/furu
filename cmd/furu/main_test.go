package main

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/launch"
	"github.com/tik-choco/furu/internal/preflight"
	usagepkg "github.com/tik-choco/furu/internal/usage"
)

func TestLaunchArgs(t *testing.T) {
	for _, tc := range []struct {
		name             string
		input, want      []string
		noUpdate, noPull bool
	}{
		{
			name: "no update", noUpdate: true,
			input: []string{"--resume", "session", "--no-update", "-c", "--", "--no-update"},
			want:  []string{"--resume", "session", "-c", "--", "--no-update"},
		},
		{
			name: "no pull", noPull: true,
			input: []string{"--resume", "session", "--no-pull", "-c", "--", "--no-pull"},
			want:  []string{"--resume", "session", "-c", "--", "--no-pull"},
		},
		{
			name: "both flags before separator", noUpdate: true, noPull: true,
			input: []string{"--no-update", "--no-pull", "-c"},
			want:  []string{"-c"},
		},
		{
			name:  "both flags after separator",
			input: []string{"--", "--no-update", "--no-pull"},
			want:  []string{"--", "--no-update", "--no-pull"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, noUpdate, noPull := launchArgs(tc.input)
			if !slices.Equal(got, tc.want) || noUpdate != tc.noUpdate || noPull != tc.noPull {
				t.Fatalf("launchArgs = %q, %v, %v, want %q, %v, %v", got, noUpdate, noPull, tc.want, tc.noUpdate, tc.noPull)
			}
		})
	}
}

func TestOrchestratorPlanCapacity(t *testing.T) {
	now := time.Now()
	paths := preflight.Result{CodexPath: "codex", AgyPath: "agy"}
	cx := usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Used: 25}}}
	ag := usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Used: 35}}}
	cfg := config.Defaults()
	check := func(want string) {
		t.Helper()
		got, reason, _, err := orchestratorFallback(paths, usagepkg.Snapshot{}, cx, ag, cfg, nil, now)
		if err != nil || got != want {
			t.Fatal(got, reason, err, want)
		}
	}
	check("codex")
	cfg.Plans = map[string]string{"agy": "ultra20"}
	check("agy")
	cfg.Capacity = map[string]float64{"agy": 1}
	check("codex")
	paths.ClaudePath = "claude"
	check("claude") // preserve coordinator preference
}

func TestOrchestratorFallback(t *testing.T) {
	now := time.Now()
	cfg := config.Defaults()
	snap := func(p float64) usagepkg.Snapshot {
		return usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Used: p}}}
	}
	ready := preflight.Result{ClaudePath: "claude", CodexPath: "codex", AgyPath: "agy"}
	for _, tc := range []struct {
		name           string
		paths          preflight.Result
		cl, cx, ag     usagepkg.Snapshot
		args, fallback []string
		want           string
	}{
		{"Claude preferred", ready, snap(99), snap(0), snap(0), nil, nil, "claude"},
		{"Codex preferred", ready, snap(100), snap(30), snap(20), nil, nil, "codex"},
		{"agy headroom", ready, snap(100), snap(70), snap(20), []string{"hello"}, []string{"-i", "hello"}, "agy"},
		{"agy unavailable", ready, snap(100), snap(90), usagepkg.Snapshot{ObservedAt: now, Unavailable: true, Error: "not logged in"}, nil, nil, "codex"},
		{"Codex exhausted", ready, snap(100), snap(100), snap(40), nil, nil, "agy"},
		{"Codex signed out", preflight.Result{ClaudePath: "claude", ClaudeAuthFailed: true, CodexPath: "codex", CodexAuthFailed: true, AgyPath: "agy"}, snap(0), snap(0), snap(20), nil, nil, "agy"},
		{"agy missing", preflight.Result{CodexPath: "codex"}, snap(100), snap(99), snap(0), nil, nil, "codex"},
		{"Codex missing", preflight.Result{AgyPath: "agy"}, snap(100), snap(0), snap(0), nil, nil, "agy"},
		{"both unknown", ready, snap(100), usagepkg.Snapshot{}, usagepkg.Snapshot{}, nil, nil, "codex"},
		{"agy unknown high Codex", ready, snap(100), snap(85), usagepkg.Snapshot{}, nil, nil, "agy"},
		{"all exhausted", ready, snap(100), snap(100), snap(100), nil, nil, ""},
		{"agy literal", ready, snap(100), snap(100), snap(0), []string{"--", "--hello"}, []string{"-i", "--hello"}, "agy"},
		{"agy resume UUID", ready, snap(100), snap(100), snap(0), []string{"--resume", "11111111-2222-4333-8444-555555555555"}, []string{"--from-claude", "11111111-2222-4333-8444-555555555555"}, "agy"},
		{"resume prefers official import", ready, snap(100), snap(99), snap(0), []string{"--resume=11111111-2222-4333-8444-555555555555"}, []string{"--from-claude", "11111111-2222-4333-8444-555555555555"}, "codex"},
		{"agy rejects Claude-specific args", ready, snap(100), snap(100), snap(0), []string{"--continue"}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reason, args, err := orchestratorFallback(tc.paths, tc.cl, tc.cx, tc.ag, cfg, tc.args, now)
			if tc.want == "" {
				if err == nil {
					t.Fatal("expected error", got, reason, args)
				}
				return
			}
			if err != nil || got != tc.want || reason == "" || !slices.Equal(args, tc.fallback) {
				t.Fatalf("got %q (%s) %v %v, want %q %v", got, reason, args, err, tc.want, tc.fallback)
			}
		})
	}
}

func TestHandoffBackend(t *testing.T) {
	now := time.Now()
	cfg := config.Defaults()
	blocked := usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Used: 100}}}
	ready := preflight.Result{CodexPath: "codex", AgyPath: "agy"}
	for _, tc := range []struct {
		paths  preflight.Result
		cx, ag usagepkg.Snapshot
		want   string
	}{
		{ready, usagepkg.Snapshot{}, usagepkg.Snapshot{}, "codex"},
		{ready, blocked, usagepkg.Snapshot{}, "agy"},
		{preflight.Result{AgyPath: "agy"}, usagepkg.Snapshot{}, usagepkg.Snapshot{}, "agy"},
		{preflight.Result{CodexPath: "codex", CodexAuthFailed: true, AgyPath: "agy"}, usagepkg.Snapshot{}, usagepkg.Snapshot{}, "agy"},
		{ready, blocked, blocked, ""},
	} {
		if backend, reason := handoffBackend(tc.paths, tc.cx, tc.ag, cfg.OrchestratorAgy.Model, now); backend != tc.want || reason == "" {
			t.Fatal(backend, reason, tc.want)
		}
	}
}

func TestShouldHandoff(t *testing.T) {
	now := time.Now()
	blocked := usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Used: 100, ResetsAt: now.Add(time.Hour)}}}
	pending := launch.Handoff{Hook: "UserPromptSubmit"}
	failure := launch.Handoff{Hook: "StopFailure", Error: "rate_limit"}
	if !shouldHandoff(failure, usagepkg.Snapshot{}, "opus", now) || !shouldHandoff(pending, blocked, "opus", now) {
		t.Fatal("missed confirmed rate limit or pending prompt with exhausted usage")
	}
	if shouldHandoff(pending, usagepkg.Snapshot{}, "opus", now) || shouldHandoff(launch.Handoff{}, blocked, "opus", now) {
		t.Fatal("handoff without a confirmed rate limit or unfinished prompt")
	}
}

func TestAllowAutoHandoff(t *testing.T) {
	event := launch.Handoff{SessionID: "11111111-2222-4333-8444-555555555555", Hook: "StopFailure", Error: "rate_limit"}
	for _, tc := range []struct {
		code int
		err  error
		want bool
	}{
		{0, nil, true},
		{1, nil, false},
		{0, errors.New("launch failed"), false},
	} {
		var stderr bytes.Buffer
		if got := allowAutoHandoff(tc.code, tc.err, event, &stderr); got != tc.want {
			t.Fatalf("allowAutoHandoff = %v, want %v", got, tc.want)
		}
		if tc.want && stderr.Len() != 0 || !tc.want && !strings.Contains(stderr.String(), "furu codex --from-claude "+event.SessionID) {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
	}
}

func TestCodexFallback(t *testing.T) {
	now := time.Now()
	snapshot := func(model string, used float64) usagepkg.Snapshot {
		return usagepkg.Snapshot{ObservedAt: now, Windows: []usagepkg.Window{{Model: model, Used: used, ResetsAt: now.Add(time.Hour)}}}
	}
	ready := preflight.Result{ClaudePath: "claude", CodexPath: "codex"}
	for _, tc := range []struct {
		name          string
		result        preflight.Result
		claude, codex usagepkg.Snapshot
		args, want    []string
		fallback      bool
		wantError     string
	}{
		{name: "Claude available", result: ready, claude: snapshot("", 99)},
		{name: "unknown usage", result: ready},
		{name: "exhausted Claude", result: ready, claude: snapshot("", 100), fallback: true},
		{name: "initial prompt", result: ready, claude: snapshot("", 100), args: []string{"resume"}, want: []string{"--", "resume"}, fallback: true},
		{name: "literal prompt", result: ready, claude: snapshot("", 100), args: []string{"--", "-hello"}, want: []string{"--", "-hello"}, fallback: true},
		{name: "Claude resume", result: ready, claude: snapshot("", 100), args: []string{"--resume", "id"}, wantError: "furu codex"},
		{name: "Claude resume UUID", result: ready, claude: snapshot("", 100), args: []string{"--resume", "11111111-2222-4333-8444-555555555555"}, want: []string{"--from-claude", "11111111-2222-4333-8444-555555555555"}, fallback: true},
		{name: "different model exhausted", result: ready, claude: snapshot("sonnet", 100)},
		{name: "model override exhausted", result: ready, claude: snapshot("sonnet", 100), args: []string{"--model=sonnet"}, wantError: "furu codex"},
		{name: "both exhausted", result: ready, claude: snapshot("", 100), codex: snapshot("", 100), wantError: "Codex の利用枠も"},
		{name: "Codex missing", result: preflight.Result{ClaudePath: "claude"}, claude: snapshot("", 100), wantError: "PATH"},
		{name: "Codex signed out", result: preflight.Result{ClaudePath: "claude", CodexPath: "codex", CodexAuthFailed: true}, claude: snapshot("", 100), wantError: "codex login"},
		{name: "Claude missing", result: preflight.Result{CodexPath: "codex"}, fallback: true},
		{name: "Claude signed out", result: preflight.Result{ClaudePath: "claude", CodexPath: "codex", ClaudeAuthFailed: true}, fallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason, args, err := codexFallback(tc.result, tc.claude, tc.codex, "opus", tc.args, now)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil || (reason != "") != tc.fallback || !slices.Equal(args, tc.want) {
				t.Fatalf("fallback = %q, %q, %v", reason, args, err)
			}
		})
	}
}
