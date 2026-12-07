package usage

import (
	"context"
	"fmt"
	"github.com/tik-choco/furu/internal/config"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNestedClaudePlanProbe(t *testing.T) {
	t.Setenv("CLAUDECODE", "1")
	s := New(filepath.Join(t.TempDir(), "config.json"))
	now := time.Now().Add(-3 * time.Minute)
	if err := s.Save("claude", Snapshot{ObservedAt: now, Windows: []Window{{Used: 40}}}); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	probes := 0
	s.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		if strings.Join(args, " ") != "auth status" {
			t.Fatal("nested model session", args)
		}
		probes++
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestClaudeAuthPlanChild$")
		cmd.Env = append(os.Environ(), "FURU_TEST_CLAUDE_PLAN=1")
		return cmd, nil
	}
	for range 2 {
		got := s.Refresh(context.Background(), "claude", "claude", false)
		if got.Plan != "pro" || !got.ObservedAt.Equal(now) || len(got.Windows) != 1 {
			t.Fatal(got)
		}
	}
	if probes != 1 || s.Read("claude").Plan != "pro" {
		t.Fatal(probes, s.Read("claude"))
	}
}

func TestClaudeAuthPlanChild(t *testing.T) {
	if os.Getenv("FURU_TEST_CLAUDE_PLAN") != "1" {
		return
	}
	fmt.Println(`{"loggedIn":true,"subscriptionType":"pro","planTier":"pro"}`)
	os.Exit(0)
}

func TestPlanDetection(t *testing.T) {
	for _, tc := range []struct{ data, want string }{
		{`{"loggedIn":true,"subscriptionType":"pro","planTier":"pro"}`, "pro"},
		{`{"loggedIn":true,"subscriptionType":"max","planTier":"max_20x"}`, "max20"},
		{`{"loggedIn":true,"subscriptionType":"team","planTier":"team-premium"}`, "teampremium"},
		{`{"loggedIn":false,"planTier":"max20"}`, ""},
		{`{"loggedIn":true,"planTier":"unrecognized"}`, ""},
	} {
		if got := parseClaudePlan([]byte(tc.data)); got != tc.want {
			t.Fatal(tc, got)
		}
	}
	now := time.Now()
	for _, key := range []string{"planType", "plan_type"} {
		s, err := parseCodex([]byte(`{"rateLimitsByLimitId":{"codex":{"primary":{"usedPercent":20},"`+key+`":"prolite"}}}`), now)
		if err != nil || s.Plan != "prolite" || s.PlanSource != "codex rateLimits" {
			t.Fatal(s, err)
		}
	}
}

func TestCapacityChangesBothRoutingPaths(t *testing.T) {
	now := time.Now()
	candidate := func(p float64, plan string) Candidate {
		return Candidate{Snapshot: Snapshot{ObservedAt: now, Plan: plan, Windows: []Window{{Used: p}}}}
	}
	cl, cx, ag := candidate(80, ""), candidate(25, ""), candidate(35, "")
	check := func(want string) {
		t.Helper()
		if got, _ := Decide(cl, cx, ag, now); got != want {
			t.Fatal(got, want)
		}
		if got, _ := ChooseAlternative(cx, ag, now); got != want {
			t.Fatal(got, want)
		}
	}
	check("codex") // no plan: pre-existing score and preferences
	ag.Snapshot.Plan = "ultra20"
	check("agy")
	cx.Snapshot.Plan = "pro200"
	check("codex")
	ag.Capacity = 40
	check("agy")
	ag.Snapshot.Windows[0].Used = 100
	check("codex") // capacity cannot revive exhausted quota
	cl, cx, ag = candidate(40, "pro"), candidate(90, "pro200"), Candidate{Unavailable: true}
	if got, _ := Decide(cl, cx, ag, now); got != "codex" {
		t.Fatal(got)
	}
	cl.Snapshot.Plan = "max20"
	if got, _ := Decide(cl, cx, ag, now); got != "claude" {
		t.Fatal(got)
	}
}

func TestPlanCacheAndStatusLine(t *testing.T) {
	now := time.Now()
	cfg := config.Defaults()
	cfg.Plans = map[string]string{"agy": "ultra"}
	cfg.Capacity = map[string]float64{"agy": 3}
	s := New(filepath.Join(t.TempDir(), "config.json"), cfg)
	old := now.Add(-MaxAge + time.Minute)
	if err := s.Save("claude", Snapshot{ObservedAt: old, Plan: "pro", PlanSource: "claude auth status", Windows: []Window{{Used: 30}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Save("claude-statusline", Snapshot{ObservedAt: now, Windows: []Window{{Used: 40}}}); err != nil {
		t.Fatal(err)
	}
	merged := s.Read("claude")
	if merged.DetectedPlan(now) != "pro" || merged.DetectedPlan(now.Add(2*time.Minute)) != "" {
		t.Fatal(merged)
	}
	if summary := s.Summary(now); !strings.Contains(summary, "plan=pro (claude auth status)") || !strings.Contains(summary, "plan=ultra (config), capacity=3") {
		t.Fatal(summary)
	}
	if !strings.Contains(s.Guidance(now), "小容量プラン") {
		t.Fatal("low plan guidance missing")
	}
}
