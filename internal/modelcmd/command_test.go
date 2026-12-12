package modelcmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
)

func TestSetAndResetPreserveOtherFields(t *testing.T) {
	e, _, _ := testEditor(t)
	run := func(args ...string) {
		t.Helper()
		if err := e.run(args, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	const initial = `{
		"allow_premium_models": ["AsTrA"],
		"worker_timeout_minutes": 45,
		"orchestrator": {"model":"claude-test-id"},
		"tiers": {
			"hard": {"codex":{"effort":"high"},"claude":{"model":"claude-custom"}},
			"normal":{"claude":{"effort":"low"}},
			"custom":{"codex":{"model":"gpt-custom"}}
		}
	}`
	if err := os.MkdirAll(filepath.Dir(e.path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	run("set", "h", "cx", "gpt-6.3-sol")
	assertConfig(t, e.path, `{
		"allow_premium_models": ["AsTrA"],
		"worker_timeout_minutes": 45,
		"orchestrator": {"model":"claude-test-id"},
		"tiers": {
			"hard": {"codex":{"model":"gpt-6.3-sol","effort":"high"},"claude":{"model":"claude-custom"}},
			"normal":{"claude":{"effort":"low"}},
			"custom":{"codex":{"model":"gpt-custom"}}
		}
	}`)
	run("set", "o", "cl", "--effort", "max")
	if got := e.cfg.Orchestrator; got != (config.Model{Model: "claude-test-id", Effort: "max"}) {
		t.Errorf("effort-only edit changed model: %+v", got)
	}
	err := e.run([]string{"set", "o", "codex", "sol"}, false, nil)
	if err == nil || !strings.Contains(err.Error(), "only supports claude") {
		t.Fatalf("orchestrator+codex was accepted: %v", err)
	}
	run("reset", "h")
	assertConfig(t, e.path, `{
		"allow_premium_models": ["AsTrA"],
		"worker_timeout_minutes": 45,
		"orchestrator": {"effort":"max","model":"claude-test-id"},
		"tiers": {
			"normal":{"claude":{"effort":"low"}},
			"custom":{"codex":{"model":"gpt-custom"}}
		}
	}`)
	run("reset")
	assertConfig(t, e.path, `{"allow_premium_models":["AsTrA"],"worker_timeout_minutes":45,"tiers":{"custom":{"codex":{"model":"gpt-custom"}}}}`)
	if e.cfg.Orchestrator != config.Defaults().Orchestrator || e.cfg.Tiers["hard"] != config.Defaults().Tiers["hard"] {
		t.Errorf("defaults were not restored: %+v", e.cfg)
	}
}

func TestTargetAliases(t *testing.T) {
	for alias, want := range map[string]string{
		"o": "orchestrator", "s": "simple", "n": "normal", "h": "hard", "vh": "very_hard",
	} {
		if got, err := config.ParseTarget(alias); err != nil || got != want {
			t.Errorf("target %q = %q, %v, want %q", alias, got, err, want)
		}
	}
}

func TestPremiumSettingsDisplay(t *testing.T) {
	e, out, warnings := testEditor(t)
	for _, args := range [][]string{{"set", "vh", "cx", "GPT-6.2-ASTRA"}, {"set", "o", "cl", "claude-fable-5-2"}} {
		if err := e.run(args, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	if e.cfg.Orchestrator.Model != "claude-fable-5-2" || e.cfg.Tiers["very_hard"].Codex.Model != "GPT-6.2-ASTRA" {
		t.Fatal(e.cfg)
	}
	for _, label := range []string{"premium: not allowed → sol", "premium: not allowed → opus"} {
		if !strings.Contains(out.String(), label) {
			t.Fatal(out.String())
		}
	}
	for _, family := range []string{`"astra"`, `"fable"`} {
		if !strings.Contains(warnings.String(), "add "+family+" to the allow_premium_models list or set the field to true") {
			t.Fatal(warnings.String())
		}
	}
	out.Reset()
	models.PrintPremiumWarnings(out, e.cfg, e.catalog)
	if !strings.Contains(out.String(), "premium: not allowed → sol") || !strings.Contains(out.String(), "premium: not allowed → opus") {
		t.Fatal(out.String())
	}
	if err := json.Unmarshal([]byte(`["astra"]`), &e.cfg.AllowPremiumModels); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	models.PrintPremiumWarnings(out, e.cfg, e.catalog)
	if strings.Contains(out.String(), "premium: not allowed → sol") || !strings.Contains(out.String(), "premium: not allowed → opus") {
		t.Fatal(out.String())
	}
	if err := json.Unmarshal([]byte(`true`), &e.cfg.AllowPremiumModels); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	models.PrintPremiumWarnings(out, e.cfg, e.catalog)
	if out.Len() != 0 {
		t.Fatal(out.String())
	}
}

func TestScriptedInteractiveEdit(t *testing.T) {
	e, out, _ := testEditor(t)
	// Hard, Codex, first choice (sol family), keep existing effort. Then
	// orchestrator, Claude, type a pinned model, choose max, and exit.
	input := strings.NewReader("4\n1\n1\n\n1\n1\nclaude-custom-5\n5\n\n")
	if err := e.run(nil, true, input); err != nil {
		t.Fatal(err)
	}
	assertConfig(t, e.path, `{
		"orchestrator":{"model":"claude-custom-5","effort":"max"},
		"tiers":{"hard":{"codex":{"model":"sol"}}}
	}`)
	for _, want := range []string{
		"1) sol → gpt-6.3-sol", "2) gpt-6.3-sol", "Effort (Enter to keep xhigh)",
		"2) xhigh", "5) max", "config: " + e.path,
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("interactive output missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out.String(), "config: ") != 3 {
		t.Errorf("expected initial table and two updated tables:\n%s", out)
	}
}

func TestCatalogValidation(t *testing.T) {
	e, out, warnings := testEditor(t)
	if err := e.run([]string{"set", "vh", "codex", "gpt-unknown"}, false, nil); err == nil {
		t.Fatal("accepted a pin absent from an available catalog")
	}
	if err := e.run([]string{"set", "vh", "codex", "luna"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), `family "luna" could not be resolved`) ||
		!strings.Contains(out.String(), "luna → ?") {
		t.Fatalf("missing unresolved family warning or label. Output %q  Warnings %q", out, warnings)
	}
	if err := e.run([]string{"set", "vh", "codex", "sol", "ultra"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), `does not list effort "ultra"`) {
		t.Fatalf("missing unsupported effort warning: %s", warnings)
	}
	out.Reset()
	if err := e.run([]string{"list"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "gpt-6.3-sol\thigh, xhigh") || !strings.Contains(out.String(), "opus, sonnet, haiku") {
		t.Fatalf("catalog list = %q", out)
	}

	offline, _, warnings := testEditor(t)
	offline.fetch = func() (models.Catalog, error) { return models.Catalog{}, errors.New("offline") }
	if err := offline.run([]string{"set", "s", "codex", "gpt-unknown"}, false, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.String(), "could not verify model") {
		t.Fatalf("missing offline pin warning: %s", warnings)
	}
}

func TestAgyModelCommands(t *testing.T) {
	e, out, _ := testEditor(t)
	e.fetchAgy = func() (models.AgyCatalog, error) {
		return models.AgyCatalog{IDs: []string{"gemini-4-neon-high", "gemini-4-neon-xhigh", "gemini-4-hydrogen-medium"}}, nil
	}
	run := func(args ...string) {
		t.Helper()
		if err := e.run(args, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	run("set", "n", "ag", "gemini-neon", "xhigh")
	run("set", "n", "cx", "--effort", "medium")
	run("set", "h", "agy", "gemini-4-neon-high")
	if model := e.cfg.Model("hard", "agy"); model.Model != "gemini-4-neon-high" || model.Effort != "high" {
		t.Fatal(model)
	}
	run("set", "h", "agy", "--effort", "xhigh")
	if model := e.cfg.Model("hard", "agy"); model.Model != "gemini-4-neon" || model.Effort != "xhigh" {
		t.Fatal(model)
	}
	for _, args := range [][]string{
		{"set", "h", "agy", "gemini-4-neon-high", "low"},
	} {
		if err := e.run(args, false, nil); err == nil {
			t.Fatal("accepted", args)
		}
	}
	run("set", "o", "ag", "gemini-pro-orchestrator-neon")
	run("set", "o", "cl", "opus", "max")
	if e.cfg.Model("orchestrator", "agy").Model != "gemini-pro-orchestrator-neon" {
		t.Fatal("agy orchestrator model was not set")
	}
	run("reset", "o", "ag")
	if e.cfg.OrchestratorAgy != config.Defaults().OrchestratorAgy || e.cfg.Orchestrator.Effort != "max" {
		t.Fatal("orchestrator backend reset did not preserve sibling")
	}
	run("reset", "o")
	run("reset", "n", "ag")
	assertConfig(t, e.path, `{"tiers":{"normal":{"codex":{"effort":"medium"}},"hard":{"agy":{"model":"gemini-4-neon","effort":"xhigh"}}}}`)
	if e.cfg.Model("normal", "agy") != config.Defaults().Model("normal", "agy") {
		t.Fatal("agy defaults not restored")
	}
	out.Reset()
	run("list")
	if !strings.Contains(out.String(), "agy families:") || !strings.Contains(out.String(), "gemini-4-neon-xhigh") {
		t.Fatal(out.String())
	}
	out.Reset()
	// Normal, agy, first family (Hydrogen), first available effort.
	if err := e.run(nil, true, strings.NewReader("3\n3\n1\n1\n\n")); err != nil {
		t.Fatal(err)
	}
	if model := e.cfg.Model("normal", "agy"); model.Model != "gemini-hydrogen" || model.Effort != "medium" {
		t.Fatal(model)
	}
}

func testEditor(t *testing.T) (*editor, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	out, warnings := new(bytes.Buffer), new(bytes.Buffer)
	e := &editor{
		cfg:  config.Defaults(),
		path: filepath.Join(t.TempDir(), "furu", "config.json"),
		out:  out, stderr: warnings,
		fetch: func() (models.Catalog, error) {
			return models.Catalog{Codex: []models.Model{{Slug: "gpt-6.3-sol", Efforts: []string{"high", "xhigh"}}}}, nil
		},
	}
	return e, out, warnings
}

func assertConfig(t *testing.T, path, expected string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(r io.Reader) map[string]any {
		t.Helper()
		var doc map[string]any
		if err := json.NewDecoder(r).Decode(&doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	if !reflect.DeepEqual(decode(bytes.NewReader(data)), decode(strings.NewReader(expected))) {
		t.Fatalf("config = %s, want %s", data, expected)
	}
}
