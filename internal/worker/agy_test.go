package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/usage"
)

func enableAgy(r *Runner) {
	original := r.lookPath
	r.lookPath = func(name string) (string, error) {
		if name == "agy" {
			return name, nil
		}
		return original(name)
	}
}

func TestAgyArgs(t *testing.T) {
	task := "test\n--model literal & %text%"
	model := config.Model{Model: "gemini-4-neon", Effort: "high"}
	for _, write := range []bool{false, true} {
		mode := "plan"
		if write {
			mode = "accept-edits"
		}
		want := []string{"-p", task, "--output-format", "json", "--print-timeout", "0s", "--disable-slash-commands", "--sandbox", "--mode", mode, "--add-dir", "other dir", "--model", "gemini-4-neon", "--effort", "high"}
		if write {
			want = slices.Insert(want, slices.Index(want, "--add-dir"), "--settings", `{"toolPermission":"proceed-in-sandbox"}`)
		}
		if got := agyArgs(model, write, task, []string{"other dir"}); !slices.Equal(got, want) {
			t.Fatal(got, want)
		}
	}
	model.Model = "gemini-4-neon-low"
	if args := agyArgs(model, false, task, nil); slices.Contains(args, "--effort") || args[len(args)-1] != model.Model {
		t.Fatal("pinned variant must not have separate effort", args)
	}
}

func TestAgyWorkerModelFallback(t *testing.T) {
	for _, offline := range []bool{false, true} {
		r := testRunner(t, "success")
		enableAgy(r)
		setThreeUsage(t, r, 10, 10, 10)
		tier := r.cfg.Tiers["very_hard"]
		tier.Agy = config.Model{Model: "gemini-carbon", Effort: "xhigh"}
		r.cfg.Tiers["very_hard"] = tier
		want := "gemini-4-neon-high"
		if offline {
			want = tier.Agy.Model
		}
		command := r.command
		r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
			if offline && args[0] == "models" {
				return nil, fmt.Errorf("offline")
			}
			if args[0] == "-p" {
				if i := slices.Index(args, "--model"); i < 0 || args[i+1] != want {
					t.Errorf("unexpected args: %q", args)
				}
			}
			return command(ctx, path, args...)
		}
		got := r.Run(context.Background(), Request{Task: "test", Tier: "very_hard", Backend: "agy"})
		if got.IsError || !strings.Contains(got.Text, "model="+want) || strings.Contains(got.Text, "model fallback:") == offline {
			t.Fatal(got)
		}
	}
}

func TestAgyWorkerWithImagesAndCachedProbes(t *testing.T) {
	r := testRunner(t, "success")
	enableAgy(r)
	command := r.command
	var probes, catalogs atomic.Int32
	var workerCalls int
	root := t.TempDir()
	cwd := filepath.Join(root, "project")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	image := filepath.Join(root, "some image.png")
	if err := os.WriteFile(image, nil, 0600); err != nil {
		t.Fatal(err)
	}
	r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		switch args[0] {
		case "usage":
			probes.Add(1)
		case "models":
			catalogs.Add(1)
		case "-p":
			workerCalls++
			dir := slices.Index(args, "--add-dir")
			if dir < 0 || args[dir+1] != root || !slices.Contains(args, "gemini-4-neon") || !strings.Contains(args[1], image) {
				t.Errorf("incorrect agy arguments: %q", args)
			}
		}
		return command(ctx, path, args...)
	}
	for _, write := range []bool{false, true} {
		result := r.Run(context.Background(), Request{Task: "test\nwith newline", Tier: "normal", Backend: "agy", CWD: cwd, Write: write, Images: []string{image}})
		if result.IsError || !strings.Contains(result.Text, "backend=agy model=gemini-4-neon (gemini-neon) effort=high") || !strings.Contains(result.Text, cwd+"\ntest\nwith newline") || !strings.Contains(result.Text, image) {
			t.Fatal(result)
		}
	}
	if probes.Load() != 1 || catalogs.Load() != 1 || workerCalls != 2 {
		t.Fatal(probes.Load(), catalogs.Load(), workerCalls)
	}
}

func TestAgyFailureAndNoRetryAfterStart(t *testing.T) {
	for _, mode := range []string{"agy-error", "agy-exit"} {
		t.Run(mode, func(t *testing.T) {
			r := testRunner(t, mode)
			enableAgy(r)
			setThreeUsage(t, r, 80, 100, 10)
			result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "auto"})
			if !result.IsError || !strings.Contains(result.Text, "backend=agy") || !strings.Contains(result.Text, `status "ERROR"`) || !strings.Contains(result.Text, "invalid model selection") || strings.Contains(result.Text, "fallback:") {
				t.Fatal(result)
			}
			if mode == "agy-error" && !strings.HasSuffix(result.Text, strings.Repeat("x", stderrLimit-4)+"tail") {
				t.Fatal("wrong stderr tail")
			}
		})
	}
}

func setThreeUsage(t *testing.T, r *Runner, claude, codex, agy float64) {
	t.Helper()
	r.usage = usage.New(filepath.Join(t.TempDir(), "config.json"))
	now := time.Now()
	for backend, p := range map[string]float64{"claude": claude, "codex": codex, "agy": agy} {
		if err := r.usage.Save(backend, usage.Snapshot{ObservedAt: now, Windows: []usage.Window{{Name: "5h", Used: p}}}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgyAdaptiveRoutingAndPrestartFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cl, cx, ag     float64
		failCX, failAG bool
		want           string
		failed         bool
	}{
		{"spill", 10, 75, 5, false, false, "agy", false},
		{"agy blocked", 80, 50, 100, false, false, "codex", false},
		{"Claude preserved", 10, 95, 25, false, false, "agy", false},
		{"all blocked", 100, 100, 100, false, false, "none", true},
		{"agy start fails", 70, 80, 5, false, true, "codex", false},
		{"codex start fails", 70, 10, 20, true, false, "agy", false},
		{"two failed starts", 50, 10, 20, true, true, "claude", false},
		{"no fallback to blocked workers", 100, 100, 10, false, true, "agy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := testRunner(t, "success")
			enableAgy(r)
			setThreeUsage(t, r, tc.cl, tc.cx, tc.ag)
			command := r.command
			r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
				if tc.failCX && path == "codex" && args[0] == "exec" {
					return nil, fmt.Errorf("codex failed before start")
				}
				if tc.failAG && path == "agy" && args[0] == "-p" {
					return exec.CommandContext(ctx, filepath.Join(t.TempDir(), "missing")), nil
				}
				return command(ctx, path, args...)
			}
			got := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "auto"})
			if got.IsError != tc.failed || !strings.Contains(got.Text, "backend="+tc.want+" ") {
				t.Fatal(got)
			}
			if !tc.failed && (tc.failCX || tc.failAG) && !strings.Contains(got.Text, "fallback:") {
				t.Fatal(got)
			}
		})
	}
}

func TestAgyLoggedOutAndMissing(t *testing.T) {
	r := testRunner(t, "agy-logged-out")
	enableAgy(r)
	command := r.command
	var probes atomic.Int32
	r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		if path == "agy" {
			if args[0] != "usage" {
				t.Errorf("attempted logged-out agy: %q", args)
			}
			probes.Add(1)
		}
		return command(ctx, path, args...)
	}
	for range 2 {
		result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "agy"})
		if !result.IsError || !strings.Contains(result.Text, "not logged in") || strings.Contains(result.Text, "fallback:") {
			t.Fatal(result)
		}
	}
	if probes.Load() != 1 {
		t.Fatal("probe not cached", probes.Load())
	}
	r = testRunner(t, "success")
	result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "agy"})
	if !result.IsError || !strings.Contains(result.Text, "not found on PATH") {
		t.Fatal(result)
	}
}

func TestAgyTimeout(t *testing.T) {
	r := testRunner(t, "worker-wait")
	enableAgy(r)
	// Avoid spending the short deadline on the catalog/login probe.
	tier := r.cfg.Tiers["normal"]
	tier.Agy = config.Model{Model: "gemini-4-neon-high"}
	r.cfg.Tiers["normal"] = tier
	setThreeUsage(t, r, 0, 0, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := r.Run(ctx, Request{Task: "test", Tier: "normal", Backend: "agy"})
	if !result.IsError || !strings.Contains(result.Text, "\ntimeout") {
		t.Fatal(result)
	}
}

func TestAgyResult(t *testing.T) {
	for _, input := range []string{`{}`, `{"status":"SUCCESS"}`, `not JSON`, `{"status":"ERROR","response":"bad"}`, `{"status":"SUCCESS","response":""}`} {
		if _, err := agyResult([]byte(input), nil); err == nil {
			t.Fatal("accepted invalid result", input)
		}
	}
	if got, err := agyResult([]byte(`{"status":"SUCCESS","response":"OK\n"}`), nil); err != nil || got != "OK\n" {
		t.Fatal(got, err)
	}
	if _, err := agyResult([]byte(`{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}`), nil); err == nil || !strings.Contains(err.Error(), "command (Bash)") {
		t.Fatal("empty denied result was not reported", err)
	}
	if got, err := agyResult([]byte(`{"status":"SUCCESS","response":"partial","denied_actions":[{"action":"command"}]}`), nil); err != nil || !strings.Contains(got, "denied actions: command") {
		t.Fatal(got, err)
	}
}

func TestAgyLongTask(t *testing.T) {
	r := testRunner(t, "success")
	enableAgy(r)
	task := strings.Repeat("long \n task & \" ' ", 2000)
	dir := t.TempDir()
	result := r.Run(context.Background(), Request{Task: task, Tier: "normal", Backend: "agy", CWD: dir})
	if result.IsError || !strings.HasSuffix(result.Text, dir+"\n"+task) {
		t.Fatal("long task was not transmitted intact", result.IsError)
	}
	if _, err := agyStreamResult([]byte(`{"event":"init"}`), nil); err == nil {
		t.Fatal("missing stream result was accepted")
	}
}

func TestAgyUnavailableExcludedFromAdaptiveRouting(t *testing.T) {
	for _, tc := range []struct {
		codex, claude float64
		want          string
		failed        bool
	}{{95, 80, "codex", false}, {100, 100, "none", true}} {
		r := testRunner(t, "success")
		enableAgy(r)
		setThreeUsage(t, r, tc.claude, tc.codex, 0)
		err := r.usage.Save("agy", usage.Snapshot{ObservedAt: time.Now(), Unavailable: true, Error: "agy unavailable: not logged in"})
		if err != nil {
			t.Fatal(err)
		}
		got := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "auto"})
		if got.IsError != tc.failed || !strings.Contains(got.Text, "backend="+tc.want+" ") || !strings.Contains(got.Text, "agy unavailable") {
			t.Fatal(got)
		}
	}
}
