package usage

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const agyUsageJSON = `{
	"status":"SUCCESS","command":{"name":"usage","data":{"groups":[
		{"name":"Gemini Models","buckets":[
			{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.9,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"gemini-5h","window":"5h","remaining_fraction":0.2,"reset_time":"2026-12-07T12:55:12Z"}]},
		{"name":"Claude and GPT models","buckets":[
			{"id":"3p-weekly","window":"weekly","remaining_fraction":0,"reset_time":"1970-01-01T00:00:00Z"},
			{"id":"3p-5h","window":"5h","remaining_fraction":1}]},
		{"name":"Unknown group","buckets":[{"id":"other","remaining_fraction":0}]}
	]}}}
`

func TestParseAgy(t *testing.T) {
	now := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	s, err := parseAgy([]byte(agyUsageJSON), now)
	if err != nil || len(s.Windows) != 4 {
		t.Fatal(s, err)
	}
	if !s.Windows[0].ResetsAt.IsZero() || !s.Windows[2].ResetsAt.IsZero() ||
		s.Windows[1].ResetsAt != time.Date(2026, 12, 7, 12, 55, 12, 0, time.UTC) {
		t.Fatal("unexpected reset times", s.Windows)
	}
	for _, model := range []string{"gemini-4-neon-high", "gemini-hydrogen", "gemini-pro-orchestrator"} {
		if used, known, blocked := s.Pressure(model, now); used != 80 || !known || blocked {
			t.Fatalf("%s: %v %v %v", model, used, known, blocked)
		}
	}
	for _, model := range []string{"claude-opus-5-5-high", "claude-sonnet", "gpt-6.2-sol"} {
		if used, known, blocked := s.Pressure(model, now); used != 100 || !known || !blocked {
			t.Fatalf("%s: %v %v %v", model, used, known, blocked)
		}
	}
	if _, known, blocked := s.Pressure("unknown-custom", now); known || blocked {
		t.Fatal("unknown model must not inherit another group's quota")
	}
	s.ObservedAt = s.Windows[1].ResetsAt.Add(-time.Minute)
	if used, known, blocked := s.Pressure("gemini-4-neon", s.Windows[1].ResetsAt); math.Abs(used-10) > 1e-8 || !known || blocked {
		t.Fatal("expired 5h window counted", used, known, blocked)
	}
	if _, known, blocked := s.Pressure("claude-opus", s.ObservedAt.Add(MaxAge+time.Second)); known || blocked {
		t.Fatal("stale snapshot counted")
	}
	for _, malformed := range []string{
		`{}`,
		`{"status":"ERROR","command":{"name":"usage"}}`,
		`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h"},{"remaining_fraction":-1},{"remaining_fraction":1.1}]}]}}}`,
	} {
		if _, err := parseAgy([]byte(malformed), now); err == nil {
			t.Fatalf("accepted invalid usage: %s", malformed)
		}
	}
}

func TestAgyProbeCacheAndProfile(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("AGY_ADC_AUTH", "")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	store := New(filepath.Join(t.TempDir(), "config.json"))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probes := 0
	mode := "success"
	store.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		probes++
		if path != "agy" || strings.Join(args, " ") != "usage --json" {
			t.Fatal(path, args)
		}
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAgyUsageChild$")
		cmd.Env = append(os.Environ(), "FURU_AGY_USAGE_CHILD="+mode)
		return cmd, nil
	}
	ctx := context.Background()
	s := store.Refresh(ctx, "agy", "agy", false)
	if len(s.Windows) != 4 || s.Error != "" || s.Unavailable {
		t.Fatal(s)
	}
	store.Refresh(ctx, "agy", "agy", false)
	if probes != 1 {
		t.Fatal("agy cache was not reused", probes)
	}
	if summary := store.Summary(time.Now()); !strings.Contains(summary, "agy: gemini-weekly") || !strings.Contains(summary, "3p-weekly 100.0% used") {
		t.Fatal(summary)
	}
	store.Record(Event{Backend: "agy"})
	var stats bytes.Buffer
	store.PrintStats(&stats)
	if !strings.Contains(stats.String(), "agy=1") {
		t.Fatal(stats.String())
	}
	profileA := store.path("agy")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "adc-profile-b.json")
	if store.path("agy") == profileA || !store.Read("agy").ObservedAt.IsZero() {
		t.Fatal("agy profile cache leaked")
	}
	mode = "logged-out"
	s = store.Refresh(ctx, "agy", "agy", false)
	if !s.Unavailable || !strings.Contains(s.Error, "not logged in") {
		t.Fatal(s)
	}
	store.Refresh(ctx, "agy", "agy", false)
	if probes != 2 {
		t.Fatal("failed login probe was not cached", probes)
	}
	mode = "unknown"
	s = store.Refresh(ctx, "agy", "agy", true)
	if s.Unavailable || s.Error == "" {
		t.Fatal("transient failure should leave usage unknown", s)
	}
}

func TestAgyUsageChild(t *testing.T) {
	switch os.Getenv("FURU_AGY_USAGE_CHILD") {
	case "success":
		fmt.Print(agyUsageJSON)
		os.Exit(0)
	case "logged-out":
		fmt.Fprintln(os.Stderr, "Error: Please sign in to view account usage. Launch the CLI without arguments to sign in.")
		os.Exit(1)
	case "unknown":
		fmt.Fprintln(os.Stderr, "network error")
		os.Exit(2)
	}
}
