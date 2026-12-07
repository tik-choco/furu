package models

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/tik-choco/furu/internal/config"
)

func TestAgySelection(t *testing.T) {
	catalog := AgyCatalog{IDs: []string{"gemini-4-neon-medium", "gemini-4-neon-high", "gemini-4-neon-xhigh", "gemini-pro-orchestrator-neon", "gemini-4-hydrogen-medium"}}
	for _, tc := range []struct {
		id, effort, want, wantEffort string
		orchestrator, fallback       bool
	}{
		{"gemini-carbon", "xhigh", "gemini-4-neon-xhigh", "xhigh", false, true},
		{"gemini-4-carbon-low", "high", "gemini-4-neon-medium", "medium", false, true},
		{"gemini-4-carbon", "max", "gemini-4-neon-xhigh", "xhigh", false, true},
		{"gemini-neon", "high", "gemini-4-neon", "high", false, false},
		{"gemini-4-neon-high", "low", "gemini-4-neon-high", "high", false, false},
		{"gemini-hydrogen", "medium", "gemini-4-hydrogen", "medium", false, false},
		{"gemini-pro-orchestrator", "high", "gemini-pro-orchestrator-neon", "", true, true},
		{"gemini-pro-orchestrator-neon", "", "gemini-pro-orchestrator-neon", "", true, false},
	} {
		m, note := catalog.Select(config.Model{Model: tc.id, Effort: tc.effort}, tc.orchestrator)
		if m.Model != tc.want || m.Effort != tc.wantEffort || (note != "") != tc.fallback {
			t.Fatal(tc, m, note)
		}
	}
	for _, orchestrator := range []bool{true, false} {
		input := config.Model{Model: "gemini-carbon", Effort: "high"}
		if got, note := (AgyCatalog{}).Select(input, orchestrator); got != input || note != "" {
			t.Fatal(got, note)
		}
	}
	// Carbon is allowed when explicitly configured and available.
	catalog.IDs = append(catalog.IDs, "gemini-4-carbon-high", "gemini-pro-orchestrator")
	for _, input := range []config.Model{{Model: "gemini-4-carbon-high", Effort: "high"}, {Model: "gemini-pro-orchestrator"}} {
		if got, note := catalog.Select(input, input.Effort == ""); got != input || note != "" {
			t.Fatal(got, note)
		}
	}
}

func TestAgyCatalogDoesNotSelectMissingFallback(t *testing.T) {
	c := AgyCatalog{IDs: []string{"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium"}}
	for _, orchestrator := range []bool{false, true} {
		got, note := c.Select(config.Model{Model: "gemini-carbon", Effort: "high"}, orchestrator)
		if got.Model != "gemini-4-hydrogen-medium" || note == "" {
			t.Fatal(got, note)
		}
	}
	if got, note := (AgyCatalog{IDs: []string{"other-model"}}).Select(config.Model{Model: "gemini-carbon", Effort: "high"}, false); got.Model != "" || note == "" {
		t.Fatal(got, note)
	}
}

func TestAgyCatalog(t *testing.T) {
	c, err := parseAgyCatalog([]byte("Fetching available models...\r\n" +
		"gemini-4-neon-high\tGemini 4 Neon (High)\r\n" +
		"gemini-4-neon-xhigh\tGemini 4 Neon (XHigh)\r\n" +
		"gemini-5-neon-high\tGemini 5 Neon\r\n" +
		"gemini-5-neon-low\tGemini 5 Neon\r\n" +
		"claude-opus-5-9-high\tOpus 5.9\r\n" +
		"claude-opus-5-10-high\tOpus 5.10\r\n" +
		"gemini-pro-orchestrator\tOrchestrator\r\n"))
	if err != nil || len(c.IDs) != 7 {
		t.Fatal(c, err)
	}
	for family, want := range map[string]string{"gemini-neon": "gemini-5-neon", "claude-opus": "claude-opus-5-10"} {
		if got, ok := c.Resolve(family); !ok || got != want {
			t.Fatal(family, got, ok)
		}
	}
	if got, ok := c.Efforts("gemini-neon"); !ok || !slices.Equal(got, []string{"high", "low"}) {
		t.Fatal(got, ok)
	}
	if base, effort := SplitAgyModel("gemini-4-neon-xhigh"); base != "gemini-4-neon" || effort != "xhigh" {
		t.Fatal(base, effort)
	}
	path := AgyCachePath(filepath.Join(t.TempDir(), "models-cache.json"))
	_, err = RefreshAgy(path, AgyCatalog{}, func() (AgyCatalog, error) { return c, nil })
	if err != nil {
		t.Fatal(err)
	}
	cached, err := ReadAgyCache(path)
	if err != nil || !cached.Fresh() || !slices.Equal(cached.IDs, c.IDs) {
		t.Fatal(cached, err)
	}
}
