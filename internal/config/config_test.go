package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadMissing(t *testing.T) {
	got, err := loadFile(filepath.Join(t.TempDir(), "config.json"))
	if err != nil || !reflect.DeepEqual(got, Defaults()) {
		t.Fatalf("missing config: got %+v, err %v", got, err)
	}
}

func TestPremiumPolicyAndDefaults(t *testing.T) {
	for _, input := range []string{`{}`, `{"allow_premium_models":false}`, `{"allow_premium_models":true}`} {
		cfg, err := decode("config.json", []byte(input))
		if err != nil {
			t.Fatal(err)
		}
		allow := strings.Contains(input, "true")
		if cfg.PremiumModelsAllowed() != allow || cfg.Tiers["very_hard"].Codex != (Model{Model: "sol", Effort: "xhigh"}) ||
			cfg.Tiers["very_hard"].Agy != (Model{Model: "gemini-neon", Effort: "xhigh"}) || cfg.OrchestratorAgy.Model != "gemini-pro-orchestrator-neon" {
			t.Fatal(cfg)
		}
		for _, tc := range []struct{ backend, id, alternative string }{
			{"codex", "astra", "sol"}, {"codex", "GPT-6.2-ASTRA", "sol"},
			{"claude", "claude-FABLE-5-2", "opus"}, {"claude", "fable", "opus"},
			{"codex", "sol", ""}, {"claude", "opus", ""}, {"agy", "gemini-carbon", ""},
		} {
			want := tc.id
			blocked := !allow && tc.alternative != ""
			if blocked {
				want = tc.alternative
			}
			got, note := cfg.GatePremium(tc.backend, Model{Model: tc.id, Effort: "xhigh"})
			if got != (Model{Model: want, Effort: "xhigh"}) || (note != "") != blocked {
				t.Fatal(tc, got, note)
			}
		}
	}
}

func TestLoadMerge(t *testing.T) {
	path := writeConfig(t, `{
		"orchestrator": {"model": "custom"},
		"orchestrator_agy": {"model": "gemini-pro-orchestrator-neon"},
		"worker_timeout_minutes": 45,
		"tiers": {
			"normal": {"codex": {"model": "", "effort": "medium"}, "agy": {"effort": "low"}},
			"hard": {"claude": {"model": "custom-worker"}, "agy": {"model": "claude-opus-5-5"}}
		}
	}`)
	want := Defaults()
	want.OrchestratorAgy.Model = "gemini-pro-orchestrator-neon"
	want.Orchestrator.Model = "custom"
	want.WorkerTimeoutMinutes = 45
	normal, hard := want.Tiers["normal"], want.Tiers["hard"]
	normal.Codex.Effort = "medium"
	normal.Agy.Effort = "low"
	hard.Claude.Model = "custom-worker"
	hard.Agy.Model = "claude-opus-5-5"
	want.Tiers["normal"], want.Tiers["hard"] = normal, hard
	want.remember("orchestrator", "claude", Model{Model: "custom"})
	want.remember("orchestrator", "agy", Model{Model: "gemini-pro-orchestrator-neon"})
	want.remember("normal", "codex", Model{Effort: "medium"})
	want.remember("normal", "agy", Model{Effort: "low"})
	want.remember("hard", "claude", Model{Model: "custom-worker"})
	want.remember("hard", "agy", Model{Model: "claude-opus-5-5"})

	got, err := loadFile(path)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("merged config: got %+v, err %v, want %+v", got, err, want)
	}
}

func TestLoadErrorsIncludePath(t *testing.T) {
	for name, input := range map[string]string{
		"unknown top-level field": `{"unknown": true}`,
		"unknown nested field":    `{"tiers":{"normal":{"codex":{"unknown":true}}}}`,
		"unknown agy field":       `{"tiers":{"normal":{"agy":{"unknown":true}}}}`,
		"multiple values":         `{} {}`,
		"null root":               `null`,
		"invalid timeout":         `{"worker_timeout_minutes":0}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, input)
			if _, err := loadFile(path); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("expected an error containing %s, got %v", path, err)
			}
		})
	}
}

func TestLoadCommitCommand(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"absent", `{}`, ""},
		{"empty", `{"commit_command":""}`, ""},
		{"auto", `{"commit_command":"auto"}`, "auto"},
		{"git", `{"commit_command":"git"}`, "git"},
		{"explicit", `{"commit_command":"  my-wrapper -y  "}`, "  my-wrapper -y  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadFile(writeConfig(t, tc.input))
			if err != nil || got.CommitCommand != tc.want {
				t.Errorf("loaded commit_command = %q, error = %v, want %q", got.CommitCommand, err, tc.want)
			}
		})
	}
}

func TestGitSyncEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		enabled     bool
	}{
		{"omitted", `{}`, true},
		{"enabled", `{"git_sync":true}`, true},
		{"disabled", `{"git_sync":false}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadFile(writeConfig(t, tc.input))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.GitSyncEnabled() != tc.enabled {
				t.Errorf("GitSyncEnabled() = %v, want %v", cfg.GitSyncEnabled(), tc.enabled)
			}
		})
	}
}

func TestModelEditsPreserveGitSync(t *testing.T) {
	path := writeConfig(t, `{"git_sync":false}`)
	if _, err := SetModel(path, "orchestrator", "claude", Model{Effort: "max"}); err != nil {
		t.Fatal(err)
	}
	assertDisabled := func() {
		t.Helper()
		cfg, err := loadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.GitSyncEnabled() {
			t.Fatal("model edit removed git_sync: false")
		}
	}
	assertDisabled()
	if _, err := ResetModels(path, ""); err != nil {
		t.Fatal(err)
	}
	assertDisabled()
}

func writeConfig(t *testing.T, input string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(input), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
