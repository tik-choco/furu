package config

import (
	"path/filepath"
	"testing"
)

func TestPlanDefaultsAndOverrides(t *testing.T) {
	c, err := decode("config.json", []byte(`{"plans":{"claude":"Max 20x","codex":"plus","agy":"Google AI Ultra"},"capacity":{"codex":2}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		backend, detected, plan, source string
		capacity                        float64
	}{
		{"claude", "pro", "max20", "config", 20},
		{"codex", "prolite", "plus", "config", 2},
		{"agy", "free", "ultra", "config", 5},
	} {
		if plan, source, capacity := c.Plan(tc.backend, tc.detected); plan != tc.plan || source != tc.source || capacity != tc.capacity {
			t.Fatal(tc, plan, source, capacity)
		}
	}
	for _, b := range []string{"claude", "agy", "codex"} {
		if p, s, w := Defaults().Plan(b, "unrecognized"); p != "" || s != "unknown" || w != 1 {
			t.Fatal(b, p, s, w)
		}
	}
	for _, input := range []string{`{"capacity":{"codex":0}}`, `{"capacity":{"claude":-1}}`, `{"capacity":{"other":1}}`, `{"plans":{"claude":"garbage"}}`} {
		if _, err := decode("config.json", []byte(input)); err == nil {
			t.Fatal("accepted invalid plan/capacity", input)
		}
	}
}

func TestOptimizedModelOnlyChangesDefaults(t *testing.T) {
	c, err := decode("config.json", []byte(`{"plans":{"claude":"pro","codex":"plus","agy":"free"},"tiers":{"hard":{"claude":{"model":"opus"},"codex":{"effort":"xhigh"}},"very_hard":{"agy":{"effort":"xhigh"}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target, backend string
		want            Model
	}{
		{"simple", "codex", Model{"terra", "medium"}},
		{"simple", "agy", Model{"gemini-hydrogen", "low"}},
		{"simple", "claude", Model{"haiku", "max"}},
		{"normal", "codex", Model{"sol", "medium"}},
		{"hard", "codex", Model{"sol", "xhigh"}},
		{"hard", "claude", Model{"opus", "low"}}, // explicit model equals default
		{"very_hard", "claude", Model{"sonnet", "medium"}},
		{"very_hard", "agy", Model{"gemini-hydrogen", "xhigh"}}, // explicit effort equals default
		{"orchestrator", "claude", Model{"opus", "medium"}}, // orchestrator keeps Opus
		{"orchestrator", "agy", Model{"gemini-hydrogen", "medium"}},
	} {
		if m, _ := c.OptimizedModel(tc.target, tc.backend, "max20"); m != tc.want {
			t.Fatal(tc, m)
		}
	}
	for _, b := range []string{"claude", "agy", "codex"} {
		for _, tier := range TierNames() {
			c := Defaults()
			if m, note := c.OptimizedModel(tier, b, ""); m != c.Model(tier, b) || note != "" {
				t.Fatal(tier, b, m, note)
			}
		}
	}
	path := filepath.Join(t.TempDir(), "config.json")
	c, err = SetModel(path, "hard", "claude", Model{Model: "opus"})
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := c.OptimizedModel("hard", "claude", "pro"); m.Model != "opus" {
		t.Fatal(m)
	}
	c, err = ResetModel(path, "hard", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if m, _ := c.OptimizedModel("hard", "claude", "pro"); m.Model != "sonnet" {
		t.Fatal(m)
	}
}
