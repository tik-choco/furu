package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
	"github.com/tik-choco/furu/internal/usage"
)

func TestCodexArgs(t *testing.T) {
	model := config.Model{Model: "gpt-6.2-sol", Effort: "high"}
	const cwd, output = `C:\some project`, `C:\temp dir\output.txt`
	images := []string{`C:\some project\local.png`, `C:\other dir\shared.png`}
	extraDirs := []string{`C:\other dir`}
	for _, tc := range []struct {
		write                bool
		sandbox              string
		images, dirs, prefix []string
	}{
		{false, "read-only", nil, nil, []string{"exec"}},
		{true, "workspace-write", nil, nil, []string{"exec"}},
		{false, "read-only", images, extraDirs, []string{"exec", "-i", images[0], "-i", images[1]}},
		{true, "workspace-write", images, extraDirs, []string{"exec", "-i", images[0], "-i", images[1], "--add-dir", extraDirs[0]}},
	} {
		want := append(tc.prefix, "-m", "gpt-6.2-sol", "-c", `model_reasoning_effort="high"`,
			"-s", tc.sandbox, "--skip-git-repo-check", "-C", cwd, "-o", output, "--json", "-")
		if got := codexArgs(model, tc.write, cwd, output, tc.images, tc.dirs); !slices.Equal(got, want) {
			t.Errorf("codex args = %q, want %q", got, want)
		}
	}
}

func TestPremiumWorkerExecutionAndUsage(t *testing.T) {
	for _, tc := range []struct{ backend, configured, blocked, allowed string }{
		{"codex", "astra", "gpt-6.2-sol", "gpt-6.2-astra"},
		{"codex", "GPT-6.2-ASTRA", "gpt-6.2-sol", "GPT-6.2-ASTRA"},
		{"claude", "claude-FABLE-5-2", "opus", "claude-FABLE-5-2"},
	} {
		for _, allow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%s/%t", tc.backend, tc.configured, allow), func(t *testing.T) {
				r := testRunner(t, "premium")
				if err := json.Unmarshal(fmt.Appendf(nil, "%t", allow), &r.cfg.AllowPremiumModels); err != nil {
					t.Fatal(err)
				}
				tier := r.cfg.Tiers["very_hard"]
				model := config.Model{Model: tc.configured, Effort: "xhigh"}
				if tc.backend == "codex" {
					tier.Codex = model
				} else {
					tier.Claude = model
				}
				r.cfg.Tiers["very_hard"] = tier
				root := t.TempDir()
				r.usage = usage.New(filepath.Join(root, "config.json"))
				for _, b := range []string{"codex", "claude"} {
					if err := r.usage.Save(b, usage.Snapshot{ObservedAt: time.Now(), Windows: []usage.Window{{Used: 10}}}); err != nil {
						t.Fatal(err)
					}
				}
				want := tc.blocked
				if allow {
					want = tc.allowed
				}
				command := r.command
				r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
					if args[0] == "exec" || args[0] == "-p" {
						flag := "--model"
						if path == "codex" {
							flag = "-m"
						}
						if i := slices.Index(args, flag); i < 0 || args[i+1] != want {
							t.Errorf("unexpected arguments: %q", args)
						}
					}
					return command(ctx, path, args...)
				}
				got := r.Run(context.Background(), Request{Task: "test", Tier: "very_hard", Backend: tc.backend})
				if got.IsError || !strings.Contains(got.Text, "model="+want) || !strings.Contains(got.Text, "effort=xhigh") || strings.Contains(got.Text, "premium: not allowed") == allow {
					t.Fatal(got)
				}
				data, err := os.ReadFile(filepath.Join(root, "usage", "delegates.jsonl"))
				var event usage.Event
				if err != nil || json.Unmarshal(data, &event) != nil || event.Model != want || event.Fallback == allow {
					t.Fatal(event, err, string(data))
				}
			})
		}
	}
}

func TestClaudeArgs(t *testing.T) {
	model := config.Model{Model: "claude-opus-5-5", Effort: "medium"}
	extraDirs := []string{`C:\other dir`, `D:\more images`}
	read := []string{"--disallowedTools", "Edit,Write,NotebookEdit"}
	write := []string{"--permission-mode", "acceptEdits"}
	for _, tc := range []struct {
		write               bool
		dirs, prefix, flags []string
	}{
		{false, nil, []string{"-p"}, read},
		{true, nil, []string{"-p"}, write},
		{false, extraDirs, []string{"-p", "--add-dir", extraDirs[0], "--add-dir", extraDirs[1]}, read},
		{true, extraDirs, []string{"-p", "--add-dir", extraDirs[0], "--add-dir", extraDirs[1]}, write},
	} {
		want := append(tc.prefix, "--model", "claude-opus-5-5", "--effort", "medium", "--output-format", "json")
		want = append(want, tc.flags...)
		if got := claudeArgs(model, tc.write, tc.dirs); !slices.Equal(got, want) {
			t.Errorf("claude args = %q, want %q", got, want)
		}
	}
}

func TestRunWithImages(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "project")
	shared := filepath.Join(root, "project images")
	other := filepath.Join(root, "other images")
	nested, duplicate := filepath.Join(cwd, "nested"), shared
	if runtime.GOOS == "windows" {
		nested = filepath.Join(root, "PROJECT", "nested")
		duplicate = filepath.Join(root, "PROJECT IMAGES")
	}
	images := []string{
		filepath.Join(cwd, "local.png"),
		filepath.Join(nested, "nested.png"),
		filepath.Join(shared, "shared.png"),
		filepath.Join(other, "other.png"),
		filepath.Join(duplicate, "another.png"),
	}
	for _, path := range images {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	paths := slices.Clone(images)
	paths[0] = "local.png"
	paths[2] = filepath.Join("..", "project images", "shared.png")
	const task = "画像を確認する"
	wantTask := task + "\n\n## 添付画像\n- " + strings.Join(images, "\n- ")
	codexPrefix := []string{"exec"}
	for _, image := range images {
		codexPrefix = append(codexPrefix, "-i", image)
	}
	for _, tc := range []struct {
		backend, modelFlag, report string
		prefix                     []string
	}{
		{"codex", "-m", "\n" + cwd + "\n" + wantTask, append(codexPrefix, "--add-dir", shared, "--add-dir", other)},
		{"claude", "--model", "\n" + wantTask + "\n各画像は Read ツールで開いて内容を確認すること。",
			[]string{"-p", "--add-dir", shared, "--add-dir", other}},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			r := testRunner(t, "success")
			command := r.command
			r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
				if args[0] == tc.prefix[0] {
					end := slices.Index(args, tc.modelFlag)
					if end < 0 || !slices.Equal(args[:end], tc.prefix) {
						t.Errorf("worker argv = %q, want prefix %q before %s", args, tc.prefix, tc.modelFlag)
					}
				}
				return command(ctx, path, args...)
			}
			result := r.Run(context.Background(), Request{
				Task: task, Tier: "normal", Backend: tc.backend, CWD: cwd, Images: paths, Write: true,
			})
			if result.IsError || !strings.HasSuffix(result.Text, tc.report) {
				t.Fatalf("result = %+v, want report ending in %q", result, tc.report)
			}
		})
	}
}

func TestInvalidImageDoesNotStartWorker(t *testing.T) {
	cwd := t.TempDir()
	for _, tc := range []struct{ backend, path string }{
		{"codex", "missing.png"},
		{"claude", "."},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			r := testRunner(t, "success")
			r.command = func(context.Context, string, ...string) (*exec.Cmd, error) {
				t.Error("started a command with an invalid image")
				return nil, fmt.Errorf("unexpected command")
			}
			result := r.Run(context.Background(), Request{
				Task: "test", Tier: "normal", Backend: tc.backend, CWD: cwd, Images: []string{tc.path},
			})
			if !result.IsError || !strings.HasPrefix(result.Text, "[furu] backend="+tc.backend+" ") ||
				!strings.HasSuffix(result.Text, "\nimage not found: "+filepath.Join(cwd, tc.path)) {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestAutoUsesResolvedCodexAndCachesProbes(t *testing.T) {
	r := testRunner(t, "success")
	command := r.command
	var probes, refreshes atomic.Int32
	var outputs []string
	r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		if args[0] == "login" {
			probes.Add(1)
		}
		if args[0] == "debug" {
			refreshes.Add(1)
		}
		if args[0] == "exec" {
			if len(args) < 3 || args[1] != "-m" || args[2] != "gpt-6.2-sol" {
				t.Errorf("worker argv did not use the resolved model: %q", args)
			}
			outputs = append(outputs, args[slices.Index(args, "-o")+1])
		}
		return command(ctx, path, args...)
	}
	task := "日本語のタスク\n--model value & %text%"
	dir := t.TempDir()
	for range 2 {
		result := r.Run(context.Background(), Request{Task: task, Tier: "normal", Backend: "auto", CWD: dir})
		if result.IsError || !strings.HasPrefix(result.Text, "[furu] backend=codex model=gpt-6.2-sol (sol) effort=high elapsed=") ||
			!strings.HasSuffix(result.Text, dir+"\n"+task) {
			t.Fatalf("unexpected result: %+v", result)
		}
	}
	if probes.Load() != 1 || refreshes.Load() != 1 || len(outputs) != 2 || outputs[0] == outputs[1] {
		t.Errorf("login probes = %d, catalog refreshes = %d, output paths = %q", probes.Load(), refreshes.Load(), outputs)
	}
	for _, path := range outputs {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("expected temporary output removal, stat %q: %v", path, err)
		}
	}
}

func TestFallbackAndExplicitCodexUnavailable(t *testing.T) {
	r := testRunner(t, "logged-out")
	request := Request{Task: "test task", Tier: "hard", Backend: "auto"}
	result := r.Run(context.Background(), request)
	if result.IsError || !strings.HasPrefix(result.Text, "[furu] backend=claude model=opus effort=medium elapsed=") ||
		!strings.Contains(result.Text, "\nfallback: codex login status failed") ||
		!strings.HasSuffix(result.Text, "\n"+request.Task) {
		t.Fatalf("fallback result: %+v", result)
	}

	request.Backend = "codex"
	result = r.Run(context.Background(), request)
	if !result.IsError || !strings.Contains(result.Text, "codex login status failed") || strings.Contains(result.Text, "fallback:") {
		t.Fatalf("explicit codex result: %+v", result)
	}
}

func TestUnavailableFamilyFallsBackOnlyInAuto(t *testing.T) {
	r := testRunner(t, "catalog-unavailable")
	request := Request{Task: "test", Tier: "normal", Backend: "auto"}
	const reason = `codex model family "sol" could not be resolved`
	result := r.Run(context.Background(), request)
	if result.IsError || !strings.Contains(result.Text, "fallback: "+reason) ||
		!strings.Contains(result.Text, "backend=claude model=sonnet") {
		t.Fatalf("auto result: %+v", result)
	}
	request.Backend = "codex"
	result = r.Run(context.Background(), request)
	if !result.IsError || !strings.Contains(result.Text, reason) || strings.Contains(result.Text, "fallback:") {
		t.Fatalf("explicit codex result: %+v", result)
	}

	tier := r.cfg.Tiers["normal"]
	tier.Codex.Model = "custom-codex-id"
	r.cfg.Tiers["normal"] = tier
	result = r.Run(context.Background(), request)
	if result.IsError || !strings.Contains(result.Text, "backend=codex model=custom-codex-id effort=high") {
		t.Fatalf("pinned result: %+v", result)
	}
}

func TestCodexUsesFreshCacheWithoutRefreshing(t *testing.T) {
	r := testRunner(t, "catalog-unavailable")
	_, err := models.Refresh(r.cachePath, models.Catalog{}, func() (models.Catalog, error) {
		return models.Catalog{Codex: []models.Model{{Slug: "gpt-6.3-sol"}}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	command := r.command
	r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		if args[0] == "debug" {
			t.Error("attempted to refresh a fresh cache")
		}
		return command(ctx, path, args...)
	}
	result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "codex"})
	if result.IsError || !strings.Contains(result.Text, "model=gpt-6.3-sol (sol)") {
		t.Fatalf("cached result: %+v", result)
	}
}

func TestStaleCacheRefresh(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
	}{
		{"success", "gpt-6.2-sol"},
		{"catalog-unavailable", "gpt-6.1-sol"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			r := testRunner(t, tc.mode)
			stale := models.Catalog{
				FetchedAt: time.Now().Add(-25 * time.Hour),
				Codex:     []models.Model{{Slug: "gpt-6.1-sol"}},
			}
			data, err := json.Marshal(stale)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(r.cachePath, data, 0600); err != nil {
				t.Fatal(err)
			}
			result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "codex"})
			if result.IsError || !strings.Contains(result.Text, "model="+tc.want+" (sol)") {
				t.Fatalf("result: %+v", result)
			}
		})
	}
}

func TestCodexFailureDoesNotFallBack(t *testing.T) {
	r := testRunner(t, "worker-failure")
	result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "auto"})
	header, stderr, hasStderr := strings.Cut(result.Text, "\nstderr:\n")
	if !result.IsError || !strings.Contains(header, "exit code 23)") || strings.Contains(header, "fallback:") {
		t.Errorf("unexpected failure header: %q", header)
	}
	if !hasStderr || stderr != strings.Repeat("x", stderrLimit-4)+"tail" {
		t.Errorf("expected the final %d bytes of stderr, got %d bytes", stderrLimit, len(stderr))
	}
}

func TestAdaptiveRouting(t *testing.T) {
	for _, tc := range []struct {
		claude, codex float64
		backend       string
		want          string
		failed        bool
	}{{20, 95, "auto", "claude", false}, {80, 95, "auto", "codex", false}, {100, 100, "auto", "none", true}, {20, 95, "codex", "codex", false}, {100, 20, "claude", "claude", true}} {
		t.Run(fmt.Sprintf("%g-%g-%s", tc.claude, tc.codex, tc.backend), func(t *testing.T) {
			r := testRunner(t, "success")
			r.usage = usage.New(filepath.Join(t.TempDir(), "config.json"))
			now := time.Now()
			for backend, percent := range map[string]float64{"claude": tc.claude, "codex": tc.codex} {
				if err := r.usage.Save(backend, usage.Snapshot{ObservedAt: now, Windows: []usage.Window{{Name: "5h", Used: percent, ResetsAt: now.Add(time.Hour)}}}); err != nil {
					t.Fatal(err)
				}
			}
			result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: tc.backend})
			if result.IsError != tc.failed || !strings.HasPrefix(result.Text, "[furu] backend="+tc.want+" ") {
				t.Fatal(result)
			}
		})
	}
}

func TestAdaptiveRoutingUnavailableBackend(t *testing.T) {
	for _, tc := range []struct {
		name, backend, unavailable, phase, want string
		codexPercent                            float64
		failed                                  bool
	}{
		{"Claude missing", "auto", "claude", "lookup", "codex", 95, false},
		{"Codex missing", "auto", "codex", "lookup", "claude", 20, false},
		{"Claude cannot start", "auto", "claude", "start", "codex", 95, false},
		{"Codex cannot start", "auto", "codex", "start", "claude", 20, false},
		{"Claude command rejected", "auto", "claude", "command", "codex", 95, false},
		{"no spare capacity", "auto", "claude", "lookup", "claude", 100, true},
		{"explicit Claude", "claude", "claude", "lookup", "claude", 95, true},
		{"Claude already started", "auto", "claude", "exit", "claude", 95, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode := "success"
			if tc.phase == "exit" {
				mode = "claude-worker-failure"
			}
			r := testRunner(t, mode)
			r.usage = usage.New(filepath.Join(t.TempDir(), "config.json"))
			now := time.Now()
			for backend, percent := range map[string]float64{"claude": 20, "codex": tc.codexPercent} {
				if err := r.usage.Save(backend, usage.Snapshot{ObservedAt: now, Windows: []usage.Window{{Used: percent}}}); err != nil {
					t.Fatal(err)
				}
			}
			r.lookPath = func(name string) (string, error) {
				if name == "agy" {
					return "", exec.ErrNotFound
				}
				if name == tc.unavailable && tc.phase == "lookup" {
					return "", exec.ErrNotFound
				}
				return name, nil
			}
			command := r.command
			missing := filepath.Join(t.TempDir(), "missing-executable")
			r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
				if path == tc.unavailable && (args[0] == "exec" || args[0] == "-p") {
					switch tc.phase {
					case "start":
						return exec.CommandContext(ctx, missing), nil
					case "command":
						return nil, os.ErrPermission
					}
				}
				return command(ctx, path, args...)
			}
			result := r.Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: tc.backend})
			if result.IsError != tc.failed || !strings.HasPrefix(result.Text, "[furu] backend="+tc.want+" ") {
				t.Fatal(result)
			}
			if !tc.failed && !strings.Contains(result.Text, "fallback:") {
				t.Fatal(result)
			}
		})
	}
}

func TestFailedLoginProbeExpires(t *testing.T) {
	r := testRunner(t, "logged-out")
	_, reason, err := r.codex(context.Background())
	if err != nil || reason == "" {
		t.Fatal(reason, err)
	}
	r.codexCache.current.expires = time.Now().Add(-time.Second)
	r.command = testRunner(t, "success").command
	_, reason, err = r.codex(context.Background())
	if err != nil || reason != "" {
		t.Fatal(reason, err)
	}
}

func TestWorkerTimeout(t *testing.T) {
	r := testRunner(t, "worker-wait")
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := r.Run(ctx, Request{Task: "test", Tier: "simple", Backend: "claude"})
	if !result.IsError || !strings.Contains(result.Text, "\ntimeout") {
		t.Fatalf("timeout result: %+v", result)
	}
}

func testRunner(t *testing.T, mode string) *Runner {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r := New(config.Defaults(), filepath.Join(t.TempDir(), "models-cache.json"))
	r.lookPath = func(name string) (string, error) {
		if name == "agy" {
			return "", exec.ErrNotFound
		}
		return name, nil
	}
	r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
		testArgs := append([]string{"-test.run=^TestWorkerProcess$", "--", path}, args...)
		cmd := exec.CommandContext(ctx, executable, testArgs...)
		cmd.Env = append(os.Environ(), "FURU_TEST_WORKER_MODE="+mode)
		return cmd, nil
	}
	return r
}

func TestWorkerProcess(t *testing.T) {
	mode := os.Getenv("FURU_TEST_WORKER_MODE")
	separator := slices.Index(os.Args, "--")
	if mode == "" || separator < 0 {
		return
	}
	args := os.Args[separator+2:]
	if os.Args[separator+1] == "agy" {
		switch args[0] {
		case "usage":
			if mode == "agy-logged-out" {
				fmt.Fprintln(os.Stderr, "You are not logged into Antigravity.")
				os.Exit(1)
			}
			fmt.Fprintln(os.Stdout, `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-5h","remaining_fraction":0.95}]}]}}}`)
		case "models":
			fmt.Fprintln(os.Stdout, "gemini-4-neon-high\tGemini 4 Neon (High)\ngemini-4-hydrogen-medium\tGemini 4 Hydrogen (Medium)\ngemini-4-hydrogen-low\tGemini 4 Hydrogen (Low)")
			if mode == "retry-catalog" {
				fmt.Fprintln(os.Stdout, "gemini-4-carbon-high\tGemini 4 Carbon (High)")
			}
		case "--input-format":
			var message struct {
				Event   string `json:"event"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			}
			if err := json.NewDecoder(os.Stdin).Decode(&message); err != nil || message.Event != "user" {
				os.Exit(2)
			}
			cwd, _ := os.Getwd()
			fmt.Fprintln(os.Stdout, `{"event":"init"}`)
			fmt.Fprintln(os.Stdout, `{"event":"step_update"}`)
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"event": "result", "result": map[string]string{"status": "SUCCESS", "response": cwd + "\n" + message.Message.Content}})
		case "-p":
			if mode == "model-reject" || mode == "model-reject-progress" {
				model := args[slices.Index(args, "--model")+1]
				turns, conversation := 0, ""
				if mode == "model-reject-progress" {
					turns, conversation = 1, "session"
				}
				_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"status": "ERROR", "conversation_id": conversation, "num_turns": turns, "error": fmt.Sprintf(`invalid model selection (--model %q --effort "high"): model not available`, model), "response": "", "usage": map[string]int{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}})
				os.Exit(1)
			}
			switch mode {
			case "agy-denied", "agy-denied-edit", "agy-denied-sandboxed":
				if mode != "agy-denied-sandboxed" {
					os.WriteFile(args[slices.Index(args, "--log-file")+1], []byte("Terminal sandbox unavailable: AppArmor\n"), 0600)
				}
				if mode == "agy-denied-edit" {
					os.WriteFile("edited.txt", []byte("partial"), 0600)
				}
				fmt.Fprintln(os.Stdout, `{"status":"SUCCESS","response":"","denied_actions":[{"action":"command","display_name":"Bash"}]}`)
				os.Exit(0)
			case "agy-error":
				fmt.Fprintln(os.Stdout, `{"status":"ERROR","response":"","error":"invalid model selection"}`)
				fmt.Fprint(os.Stderr, strings.Repeat("x", stderrLimit)+"tail")
			case "agy-exit":
				fmt.Fprintln(os.Stdout, `{"status":"ERROR","response":"","error":"invalid model selection"}`)
				os.Exit(1)
			case "worker-wait":
				time.Sleep(10 * time.Second)
				os.Exit(1)
			default:
				cwd, _ := os.Getwd()
				_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "SUCCESS", "response": cwd + "\n" + args[1]})
			}
		default:
			os.Exit(2)
		}
		os.Exit(0)
	}
	if args[0] == "login" {
		if mode == "logged-out" {
			fmt.Fprintln(os.Stderr, "Not logged in")
		} else {
			fmt.Fprintln(os.Stdout, "Logged in")
		}
		os.Exit(0)
	}
	if args[0] == "debug" {
		if mode == "catalog-unavailable" {
			os.Exit(1)
		}
		if mode == "premium" {
			fmt.Fprintln(os.Stdout, `{"models":[{"slug":"gpt-6.2-sol","visibility":"list"},{"slug":"gpt-6.2-astra","visibility":"list"}]}`)
		} else if mode == "retry-catalog" {
			fmt.Fprintln(os.Stdout, `{"models":[{"slug":"gpt-6.2-sol","visibility":"list"},{"slug":"gpt-6.1-terra","visibility":"list"},{"slug":"gpt-6.1-luna","visibility":"list"}]}`)
		} else {
			fmt.Fprintln(os.Stdout, `{"models":[{"slug":"gpt-6.2-sol","visibility":"list"}]}`)
		}
		os.Exit(0)
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if mode == "worker-wait" {
		time.Sleep(10 * time.Second)
		t.Fatal("test process was not killed")
	}
	if args[0] == "exec" {
		if mode == "model-reject" || mode == "model-reject-progress" {
			model := args[slices.Index(args, "-m")+1]
			message := fmt.Sprintf("The '%s' model is not supported when using Codex with a ChatGPT account.", model)
			fmt.Fprintln(os.Stdout, `{"type":"thread.started"}`, `{"type":"turn.started"}`)
			if mode == "model-reject-progress" {
				fmt.Fprintln(os.Stdout, `{"type":"item.completed","item":{"type":"command_execution"}}`)
			}
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "turn.failed", "error": map[string]string{"message": message}})
			os.Exit(1)
		}
		if mode == "codex-warning-only" || strings.HasPrefix(mode, "codex-turn-failed") {
			fmt.Fprint(os.Stderr, "WARNING: approval dummy")
			fmt.Fprintln(os.Stdout, `{"type":"thread.started","thread_id":"dummy"}`+"\n"+`{"type":"turn.started"}`)
			if mode == "codex-warning-only" {
				os.Exit(1)
			}
			if mode == "codex-turn-failed-large" {
				line := `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"` + strings.Repeat("x", 1000) + `"}}`
				for range 1500 {
					fmt.Fprintln(os.Stdout, line)
				}
			}
			message := "This content was flagged for possible cybersecurity risk. dummy"
			if mode == "codex-turn-failed-other" {
				message = "stream disconnected before completion"
			}
			encoder := json.NewEncoder(os.Stdout)
			_ = encoder.Encode(map[string]any{"type": "error", "message": message})
			_ = encoder.Encode(map[string]any{"type": "turn.failed", "error": map[string]string{"message": message}})
			os.Exit(1)
		}
		if mode == "worker-failure" {
			fmt.Fprint(os.Stderr, "old output"+strings.Repeat("x", stderrLimit)+"tail")
			os.Exit(23)
		}
		output := args[slices.Index(args, "-o")+1]
		if err := os.WriteFile(output, append([]byte(filepath.Clean(cwd)+"\n"), input...), 0600); err != nil {
			t.Fatal(err)
		}
		fmt.Fprint(os.Stdout, "discard this")
	} else {
		if mode == "model-reject" || mode == "model-reject-progress" {
			model := args[slices.Index(args, "--model")+1]
			used := 0
			if mode == "model-reject-progress" {
				used = 10
			}
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"type": "result", "is_error": true, "terminal_reason": "api_error", "api_error_type": "not_found_error", "num_turns": 1, "duration_api_ms": 0, "modelUsage": map[string]any{}, "usage": map[string]int{"input_tokens": used, "output_tokens": 0, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}, "result": fmt.Sprintf("There's an issue with the selected model (%s). It may not exist or you may not have access to it. Run --model to pick a different model.", model)})
			os.Exit(1)
		}
		if mode == "claude-worker-failure" {
			os.Exit(23)
		}
		_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"type": "result", "result": string(input)})
	}
	os.Exit(0)
}
