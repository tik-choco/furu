package worker

import (
	"context"
	"github.com/tik-choco/furu/internal/config"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestPreWorkModelRetry(t *testing.T) {
	for _, backend := range []string{"codex", "claude", "agy"} {
		for _, mode := range []string{"success-after-retry", "rejected-twice", "progress"} {
			t.Run(backend+"/"+mode, func(t *testing.T) {
				r := testRunner(t, "retry-catalog")
				enableAgy(r)
				setThreeUsage(t, r, 10, 10, 10)
				tier := r.cfg.Tiers["hard"]
				tier.Agy = config.Model{Model: "gemini-carbon", Effort: "high"}
				r.cfg.Tiers["hard"] = tier
				first, second := map[string]string{"codex": "gpt-6.2-sol", "claude": "opus", "agy": "gemini-4-carbon"}[backend], map[string]string{"codex": "gpt-6.1-terra", "claude": "sonnet", "agy": "gemini-4-neon"}[backend]
				command := r.command
				var calls []string
				r.command = func(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
					cmd, err := command(ctx, path, args...)
					if path == backend && (args[0] == "exec" || args[0] == "-p") {
						flag := "--model"
						if backend == "codex" {
							flag = "-m"
						}
						calls = append(calls, args[slices.Index(args, flag)+1])
						child := "model-reject"
						if mode == "progress" {
							child = "model-reject-progress"
						} else if mode == "success-after-retry" && len(calls) == 2 {
							child = "success"
						}
						cmd.Env = append(cmd.Env, "FURU_TEST_WORKER_MODE="+child)
					}
					return cmd, err
				}
				got := r.Run(context.Background(), Request{Task: "test", Tier: "hard", Backend: backend})
				want := []string{first, second}
				if mode == "progress" {
					want = []string{first}
				}
				if !slices.Equal(calls, want) || got.IsError != (mode != "success-after-retry") || strings.Contains(got.Text, "one retry") != (mode != "progress") {
					t.Fatal(calls, want, got)
				}
			})
		}
	}
}

func TestModelRejectionNeedsStructuredProof(t *testing.T) {
	msg := `{"type":"turn.failed","error":{"message":"The 'gpt-6.2-sol' model is not supported when using Codex with a ChatGPT account."}}`
	if codexRejected("gpt-6.2-sol", []byte(`{"type":"item.started","item":{"type":"command_execution"}}`+"\n"+msg)) {
		t.Fatal("retry after tool invocation")
	}
	if codexRejected("gpt-6.2-sol", []byte(msg+"\nnot JSON")) {
		t.Fatal("retry with incomplete event stream")
	}
	if modelRejected("claude", "opus", []byte(`{"type":"result","is_error":true,"result":"There's an issue with the selected model (opus). It may not exist or you may not have access to it."}`), nil, false) {
		t.Fatal("retry without token/turn proof")
	}
	if modelRejected("agy", "gemini-neon", []byte(`{"status":"ERROR","error":"invalid model selection (--model \"gemini-neon\"): model not available"}`), nil, false) {
		t.Fatal("retry without turn proof")
	}
}

func TestWorkerPlanOptimizationAndSimpleModels(t *testing.T) {
	r := testRunner(t, "retry-catalog")
	enableAgy(r)
	setThreeUsage(t, r, 20, 20, 20)
	r.cfg.Plans = map[string]string{"claude": "pro", "codex": "plus", "agy": "free"}
	for _, tc := range []struct{ tier, backend, want string }{
		{"simple", "codex", "model=gpt-6.1-terra (terra) effort=medium"},
		{"simple", "agy", "model=gemini-4-hydrogen (gemini-hydrogen) effort=low"},
		{"hard", "claude", "model=sonnet effort=low"},
		{"normal", "codex", "model=gpt-6.2-sol (sol) effort=medium"},
		{"normal", "agy", "model=gemini-4-hydrogen (gemini-hydrogen) effort=medium"},
	} {
		got := r.Run(context.Background(), Request{Task: "test", Tier: tc.tier, Backend: tc.backend})
		if got.IsError || !strings.Contains(got.Text, tc.want) {
			t.Fatal(tc, got)
		}
	}
}
