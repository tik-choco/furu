package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tik-choco/furu/internal/commitcmd"
	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/gitsync"
	"github.com/tik-choco/furu/internal/launch"
	"github.com/tik-choco/furu/internal/mcp"
	"github.com/tik-choco/furu/internal/modelcmd"
	"github.com/tik-choco/furu/internal/models"
	"github.com/tik-choco/furu/internal/preflight"
	usagepkg "github.com/tik-choco/furu/internal/usage"
	"github.com/tik-choco/furu/internal/worker"
)

const usage = `使い方
  furu [--no-update] [--no-pull] [Claude の引数 ...]  確認後、Claude を起動（利用不可なら Codex / agy）
  furu codex [Codex の引数 ...]                      Codex を司令塔として起動
  furu agy [agy の引数 ...]                          agy を司令塔として起動
  furu codex --from-claude <session-id|transcript.jsonl> Claude の会話を移行して再開
  furu doctor                                       バージョンとログイン状態を表示
  furu update                                       古い CLI を更新
  furu config                                       設定ファイルのパスと有効な設定を表示
  furu model [list | set | reset]                    モデル設定を表示・変更
  furu status [--cached]                            利用枠と委譲実績を表示
  furu mcp                                          司令塔が起動する stdio MCP サーバー
  furu help | -h | --help                           ヘルプを表示
`

func main() {
	code, err := run(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "furu:", err)
	}
	os.Exit(code)
}

func run(args []string) (int, error) {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			fmt.Fprint(os.Stdout, usage)
			return 0, nil
		case "handoff-hook":
			if len(args) != 2 {
				return 1, fmt.Errorf("usage: furu handoff-hook <marker>")
			}
			if err := launch.CaptureHandoff(args[1], os.Stdin); err != nil {
				return 1, err
			}
			return 0, nil
		case "doctor":
			result := preflight.Check(preflight.Options{Versions: true, Login: true}, os.Stdout, os.Stderr)
			cfg, path, err := config.Load()
			if err != nil {
				return 1, err
			}
			showCommit(commitcmd.Resolve(cfg.CommitCommand))
			store := usagepkg.New(path, cfg)
			_, _, agyUsage := store.RefreshAll(context.Background(), result.ClaudePath, result.CodexPath, result.AgyPath, true)
			if result.AgyPath != "" {
				preflight.ReportAgyLogin(agyUsage, os.Stderr)
			}
			fmt.Fprintln(os.Stdout, store.Summary(time.Now()))
			return 0, nil
		case "update":
			preflight.Check(preflight.Options{Versions: true, Update: true}, os.Stdout, os.Stderr)
			return 0, nil
		}
	}

	cfg, path, err := config.Load()
	if err != nil {
		return 1, err
	}
	cachePath := models.CachePath(path)
	usageStore := usagepkg.New(path, cfg)
	if len(args) > 0 {
		switch args[0] {
		case "agy":
			agyPath, err := exec.LookPath("agy")
			if err != nil {
				return 1, fmt.Errorf("agy: PATH に見つかりません: %w", err)
			}
			commit := commitcmd.Resolve(cfg.CommitCommand)
			showCommit(commit)
			defer refreshAndPoll(cfg, usageStore, cliPaths())()
			cfg = withDetectedPlans(cfg, usageStore)
			return launch.RunAgy(agyPath, cfg, commit, args[1:])
		case "codex":
			codexPath, err := exec.LookPath("codex")
			if err != nil {
				return 1, fmt.Errorf("codex: PATH に見つかりません: %w", err)
			}
			commit := commitcmd.Resolve(cfg.CommitCommand)
			showCommit(commit)
			defer refreshAndPoll(cfg, usageStore, cliPaths())()
			cfg = withDetectedPlans(cfg, usageStore)
			if len(args) > 1 && args[1] == "--from-claude" {
				if len(args) != 3 {
					return 1, fmt.Errorf("usage: furu codex --from-claude <session-id|transcript.jsonl>")
				}
				cwd, err := os.Getwd()
				if err != nil {
					return 1, err
				}
				event, err := launch.HandoffFromTranscript(args[2], cwd)
				if err != nil {
					return 1, err
				}
				return resumeHandoff(codexPath, cfg, commit, event)
			}
			return launch.RunCodex(codexPath, cfg, commit, args[1:])
		case "config":
			fmt.Fprintln(os.Stdout, path)
			encoder := json.NewEncoder(os.Stdout)
			encoder.SetIndent("", "  ")
			if cfg.AllowPremiumModels == nil {
				cfg.AllowPremiumModels = &config.PremiumPolicy{}
			}
			if err := encoder.Encode(cfg); err != nil {
				return 1, err
			}
			catalog, _ := models.ReadCache(cachePath)
			models.PrintPremiumWarnings(os.Stdout, cfg, catalog)
			commit := commitcmd.Resolve(cfg.CommitCommand)
			command := commit.Command
			if command == "" {
				command = "git"
			}
			fmt.Fprintf(os.Stdout, "commit: %s (%s)\n", command, commit.Source)
			return 0, nil
		case "mcp":
			if err := mcp.Serve(os.Stdin, os.Stdout, worker.New(cfg, cachePath, usageStore)); err != nil {
				return 1, err
			}
			return 0, nil
		case "status":
			if len(args) > 2 || (len(args) == 2 && args[1] != "--cached") {
				return 1, fmt.Errorf("usage: furu status [--cached]")
			}
			if len(args) == 1 {
				cl, _ := exec.LookPath("claude")
				cx, _ := exec.LookPath("codex")
				ag, _ := exec.LookPath("agy")
				usageStore.RefreshAll(context.Background(), cl, cx, ag, true)
			}
			fmt.Fprintln(os.Stdout, usageStore.Summary(time.Now()))
			usageStore.PrintStats(os.Stdout)
			return 0, nil
		case "usage-statusline":
			return 0, usageStore.StatusLine(os.Stdin, os.Stdout, time.Now())
		case "agy-statusline":
			return 0, usageStore.AgyStatusLine(os.Stdin, os.Stdout, time.Now())
		case "agy-usage-hook":
			if len(args) != 2 {
				return 1, fmt.Errorf("usage: furu agy-usage-hook <state>")
			}
			return 0, usageStore.AgyHook(args[1], os.Stdin, os.Stdout, time.Now())
		case "usage-hook":
			var input struct {
				Event string `json:"hook_event_name"`
			}
			if err := json.NewDecoder(os.Stdin).Decode(&input); err != nil {
				return 1, err
			}
			if input.Event != "UserPromptSubmit" {
				return 0, nil
			}
			return 0, json.NewEncoder(os.Stdout).Encode(map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": "UserPromptSubmit", "additionalContext": usageStore.Guidance(time.Now())}})
		case "model":
			if err := modelcmd.Run(args[1:], cfg, path, stdinIsTerminal(), os.Stdin, os.Stdout, os.Stderr); err != nil {
				return 1, err
			}
			return 0, nil
		}
	}

	claudeArgs, noUpdate, noPull := launchArgs(args)
	result := preflight.Check(preflight.Options{
		Versions: !noUpdate, Update: !noUpdate, Login: true,
	}, os.Stdout, os.Stderr)
	preflight.ShowModels(cfg, cachePath, result.CodexPath, !noUpdate, os.Stdout, os.Stderr)
	commit := commitcmd.Resolve(cfg.CommitCommand)
	showCommit(commit)
	var claudeUsage, codexUsage, agyUsage usagepkg.Snapshot
	if cfg.AdaptiveEnabled() {
		claudeUsage, codexUsage, agyUsage = usageStore.RefreshAll(context.Background(), result.ClaudePath, result.CodexPath, result.AgyPath, false)
		fmt.Fprintln(os.Stderr, usageStore.Summary(time.Now()))
	}
	cfg = withDetectedPlans(cfg, usageStore)
	routingCfg := cfg
	optimized, _ := cfg.OptimizedModel("orchestrator", "claude", "")
	configured, _ := cfg.GatePremium("claude", optimized)
	if result.AgyPath != "" && !agyUsage.Unavailable && claudeUnavailableReason(result, claudeUsage, configured.Model, claudeArgs, time.Now()) != "" {
		agyModel, _ := cfg.OptimizedModel("orchestrator", "agy", "")
		routingCfg.OrchestratorAgy, _ = launch.AgyCatalog(result.AgyPath).Select(agyModel, true)
		if routingCfg.OrchestratorAgy.Model == "" {
			result.AgyPath = ""
		}
	}
	backend, reason, fallbackArgs, err := orchestratorFallback(result, claudeUsage, codexUsage, agyUsage, routingCfg, claudeArgs, time.Now())
	if err != nil {
		return 1, err
	}
	fmt.Fprintf(os.Stderr, "furu: %s。%s を司令塔として起動します。\n", reason, backend)
	if !noPull && cfg.GitSyncEnabled() {
		gitsync.Run(os.Stdin, os.Stderr, stdinIsTerminal())
	}
	defer pollUsage(cfg, usageStore, result)()
	if backend != "claude" {
		if len(fallbackArgs) == 2 && fallbackArgs[0] == "--from-claude" {
			cwd, err := os.Getwd()
			if err != nil {
				return 1, err
			}
			event, err := launch.HandoffFromTranscript(fallbackArgs[1], cwd)
			if err != nil {
				return 1, err
			}
			if backend == "agy" {
				return resumeAgyHandoff(result.AgyPath, cfg, commit, event)
			}
			return resumeHandoff(result.CodexPath, cfg, commit, event)
		}
		if backend == "agy" {
			return launch.RunAgy(result.AgyPath, cfg, commit, fallbackArgs)
		}
		return launch.RunCodex(result.CodexPath, cfg, commit, fallbackArgs)
	}
	if cfg.AdaptiveEnabled() && stdinIsTerminal() && interactiveClaudeArgs(claudeArgs) {
		return runClaudeWithHandoff(result.ClaudePath, cfg, commit, usageStore, claudeArgs)
	}
	return launch.Run(result.ClaudePath, cfg, commit, claudeArgs)
}

func cliPaths() preflight.Result {
	cl, _ := exec.LookPath("claude")
	cx, _ := exec.LookPath("codex")
	ag, _ := exec.LookPath("agy")
	return preflight.Result{ClaudePath: cl, CodexPath: cx, AgyPath: ag}
}

func withDetectedPlans(cfg config.Config, store *usagepkg.Store) config.Config {
	if cfg.AdaptiveEnabled() {
		cfg.DetectedPlans = make(map[string]string)
		for _, b := range []string{"claude", "codex", "agy"} {
			cfg.DetectedPlans[b] = store.Read(b).DetectedPlan(time.Now())
		}
	}
	return cfg
}

func refreshAndPoll(cfg config.Config, store *usagepkg.Store, paths preflight.Result) func() {
	if cfg.AdaptiveEnabled() {
		store.RefreshAll(context.Background(), paths.ClaudePath, paths.CodexPath, paths.AgyPath, false)
	}
	return pollUsage(cfg, store, paths)
}

func pollUsage(cfg config.Config, store *usagepkg.Store, paths preflight.Result) func() {
	if !cfg.AdaptiveEnabled() {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.Poll(ctx, paths.ClaudePath, paths.CodexPath, paths.AgyPath)
	}()
	return func() { cancel(); <-done }
}

func interactiveClaudeArgs(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "-p" || arg == "--print" || strings.HasPrefix(arg, "--print=") {
			return false
		}
	}
	return true
}

func runClaudeWithHandoff(claudePath string, cfg config.Config, commit commitcmd.Result, store *usagepkg.Store, args []string) (int, error) {
	dir, err := os.MkdirTemp("", "furu-handoff-")
	if err != nil {
		return 1, err
	}
	marker := filepath.Join(dir, "rate-limit.json")
	defer func() { _ = os.Remove(marker); _ = os.Remove(dir) }()
	ctx, cancel := context.WithCancel(context.Background())
	optimized, _ := cfg.OptimizedModel("orchestrator", "claude", "")
	configured, _ := cfg.GatePremium("claude", optimized)
	model := effectiveClaudeModel(configured.Model, args)
	limited := func(event launch.Handoff) bool {
		return shouldHandoff(event, store.Read("claude"), model, time.Now())
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		notified := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				event, err := launch.ReadHandoff(marker)
				if err == nil && limited(event) && !notified {
					fmt.Fprintln(os.Stderr, "\nfuru: Claude の利用上限を検知しました。Claude を /exit で終了すると、会話を引き継いで Codex または agy を自動起動します。")
					notified = true
				} else if os.IsNotExist(err) || (err == nil && !limited(event)) {
					notified = false
				}
			}
		}
	}()
	code, runErr := launch.Run(claudePath, cfg, commit, args, marker)
	cancel()
	<-done
	event, err := launch.ReadHandoff(marker)
	if os.IsNotExist(err) {
		return code, runErr
	}
	if err != nil {
		if code != 0 || runErr != nil {
			return code, runErr
		}
		return 1, fmt.Errorf("read Claude handoff: %w", err)
	}
	if !limited(event) || !allowAutoHandoff(code, runErr, event, os.Stderr) {
		return code, runErr
	}
	// StopFailure cannot exit Claude. Wait for the original process to exit
	// normally before starting a second terminal UI or reading its transcript.
	paths := cliPaths()
	paths.CodexAuthFailed = !preflight.CheckCodexLogin(paths.CodexPath, os.Stderr)
	cx := store.Refresh(context.Background(), "codex", paths.CodexPath, false)
	ag := store.Refresh(context.Background(), "agy", paths.AgyPath, false)
	cfg = withDetectedPlans(cfg, store)
	agyModel, _ := cfg.OptimizedModel("orchestrator", "agy", ag.DetectedPlan(time.Now()))
	if paths.AgyPath != "" && !ag.Unavailable {
		agyModel, _ = launch.AgyCatalog(paths.AgyPath).Select(agyModel, true)
		if agyModel.Model == "" {
			paths.AgyPath = ""
		}
	}
	backend, reason := handoffBackend(paths, cx, ag, agyModel.Model, time.Now())
	fmt.Fprintln(os.Stderr, "furu: handoff:", reason)
	switch backend {
	case "codex":
		return resumeHandoff(paths.CodexPath, cfg, commit, event)
	case "agy":
		return resumeAgyHandoff(paths.AgyPath, cfg, commit, event)
	default:
		return 1, handoffError(event, fmt.Errorf("%s", reason))
	}
}

func handoffBackend(paths preflight.Result, codex, agy usagepkg.Snapshot, agyModel string, now time.Time) (string, string) {
	cx := usagepkg.Candidate{Snapshot: codex, Unavailable: paths.CodexPath == "" || paths.CodexAuthFailed}
	// Prefer the official import whenever possible, even if agy has more
	// headroom. Only fall back to a transcript-based continuation if needed.
	if backend, _ := usagepkg.ChooseAlternative(cx, usagepkg.Candidate{Unavailable: true}, now); backend == "codex" {
		return "codex", "Codex の公式移行 API を使用"
	}
	return usagepkg.ChooseAlternative(
		cx,
		usagepkg.Candidate{Snapshot: agy, Model: agyModel, Unavailable: paths.AgyPath == ""}, now)
}

func resumeAgyHandoff(agyPath string, cfg config.Config, commit commitcmd.Result, event launch.Handoff) (int, error) {
	args, err := launch.AgyHandoffArgs(event)
	if err != nil {
		return 1, handoffError(event, err)
	}
	fmt.Fprintln(os.Stderr, "furu: agy で Claude の履歴を読み取り作業を継続します（公式移行ではありません）。")
	code, err := launch.RunAgy(agyPath, cfg, commit, args, event.CWD)
	if err != nil {
		return code, handoffError(event, err)
	}
	return code, nil
}

func allowAutoHandoff(code int, runErr error, event launch.Handoff, stderr io.Writer) bool {
	if code == 0 && runErr == nil {
		return true
	}
	fmt.Fprintln(stderr, "furu:", handoffError(event, fmt.Errorf("Claude が正常終了しませんでした")))
	return false
}

func shouldHandoff(event launch.Handoff, usage usagepkg.Snapshot, model string, now time.Time) bool {
	if event.RateLimited() {
		return true
	}
	_, _, blocked := usage.Pressure(model, now)
	return event.Hook == "UserPromptSubmit" && blocked
}

func handoffError(event launch.Handoff, err error) error {
	return fmt.Errorf("Claude の会話引き継ぎに失敗しました: %w\n同じプロジェクトで再試行: furu codex --from-claude %s", err, event.SessionID)
}

func resumeHandoff(codexPath string, cfg config.Config, commit commitcmd.Result, event launch.Handoff) (int, error) {
	fmt.Fprintln(os.Stderr, "furu: Claude の会話を Codex に移行しています...")
	id, err := launch.ImportHandoff(context.Background(), codexPath, event)
	if err != nil {
		return 1, handoffError(event, err)
	}
	fmt.Fprintln(os.Stderr, "furu: 移行済みの会話を Codex の司令塔として再開します。")
	code, err := launch.RunCodex(codexPath, cfg, commit, []string{"resume", "-C", event.CWD, id, "Claude の利用上限で中断した依頼を引き継いでください。会話と現在の作業状態を確認し、完了済みの操作は繰り返さず、残作業を続けてください。"})
	if code != 0 || err != nil {
		fmt.Fprintf(os.Stderr, "furu: 移行済みの会話を再開するには furu codex resume %s\n", id)
	}
	return code, err
}

// codexFallback checks the orchestrator rather than the worker model. Only
// portable arguments may cross the backend boundary; Claude resume IDs and
// permission/settings flags must never be interpreted as Codex arguments.
func effectiveClaudeModel(model string, args []string) string {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--model" && i+1 < len(args) {
			model = args[i+1]
		} else if strings.HasPrefix(arg, "--model=") {
			model = strings.TrimPrefix(arg, "--model=")
		}
	}
	return model
}

func claudeUnavailableReason(result preflight.Result, claude usagepkg.Snapshot, model string, args []string, now time.Time) string {
	if result.ClaudePath == "" {
		return "Claude が見つかりません"
	} else if result.ClaudeAuthFailed {
		return "Claude のログインが無効です"
	} else if _, _, blocked := claude.Pressure(effectiveClaudeModel(model, args), now); blocked {
		return "Claude の利用枠が上限に達しました"
	}
	return ""
}

func orchestratorFallback(result preflight.Result, claude, codex, agy usagepkg.Snapshot, cfg config.Config, args []string, now time.Time) (backend, reason string, fallbackArgs []string, err error) {
	optimized, _ := cfg.OptimizedModel("orchestrator", "claude", claude.DetectedPlan(now))
	configured, _ := cfg.GatePremium("claude", optimized)
	reason = claudeUnavailableReason(result, claude, configured.Model, args, now)
	if reason == "" {
		return "claude", "Claude は利用可能", nil, nil
	}
	var comparison string
	if id := claudeResumeID(args); id != "" {
		// A specific Claude session should use the official import whenever
		// possible, rather than replacing it with a new agy conversation.
		backend, comparison = handoffBackend(result, codex, agy, cfg.OrchestratorAgy.Model, now)
	} else {
		backend, comparison = usagepkg.ChooseAlternative(
			usagepkg.Candidate{Snapshot: codex, Capacity: codex.Capacity(cfg, "codex", now), Unavailable: result.CodexPath == "" || result.CodexAuthFailed},
			usagepkg.Candidate{Snapshot: agy, Capacity: agy.ModelCapacity(cfg, "agy", cfg.OrchestratorAgy.Model, now), Model: cfg.OrchestratorAgy.Model, Unavailable: result.AgyPath == ""}, now)
	}
	reason += "。" + comparison
	switch backend {
	case "":
		return "", "", nil, fmt.Errorf("%s（furu status で確認できます）", reason)
	case "codex":
		_, fallbackArgs, err = codexFallback(result, claude, codex, configured.Model, args, now)
		return backend, reason, fallbackArgs, err
	case "agy":
		// Translate only portable arguments; never pass Claude-specific flags
		// or a Claude conversation ID to agy as its own resume ID.
		switch {
		case len(args) == 0:
			return backend, reason, nil, nil
		case claudeResumeID(args) != "":
			return backend, reason, []string{"--from-claude", claudeResumeID(args)}, nil
		case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
			return backend, reason, []string{"-i", args[0]}, nil
		case len(args) == 2 && args[0] == "--":
			return backend, reason, []string{"-i", args[1]}, nil
		default:
			return "", "", nil, fmt.Errorf("%s。Claude 専用の引数は引き継げません。furu agy で agy を起動してください", reason)
		}
	}
	return "", "", nil, fmt.Errorf("unknown orchestrator backend %q", backend)
}

func claudeResumeID(args []string) string {
	if len(args) == 2 && (args[0] == "--resume" || args[0] == "-r") && launch.SessionID(args[1]) {
		return args[1]
	}
	if len(args) == 1 {
		if id, ok := strings.CutPrefix(args[0], "--resume="); ok && launch.SessionID(id) {
			return id
		}
	}
	return ""
}

func codexFallback(result preflight.Result, claude, codex usagepkg.Snapshot, model string, args []string, now time.Time) (reason string, codexArgs []string, err error) {
	reason = claudeUnavailableReason(result, claude, model, args, now)
	if reason == "" {
		return "", nil, nil
	}
	if result.CodexPath == "" {
		return "", nil, fmt.Errorf("%s。Codex も PATH に見つかりません", reason)
	}
	if result.CodexAuthFailed {
		return "", nil, fmt.Errorf("%s。Codex を使うには codex login を実行してください", reason)
	}
	if _, _, blocked := codex.Pressure("", now); blocked {
		return "", nil, fmt.Errorf("%s。Codex の利用枠も上限に達しました（furu status で確認できます）", reason)
	}
	switch {
	case len(args) == 0:
		return reason, nil, nil
	case claudeResumeID(args) != "":
		return reason, []string{"--from-claude", claudeResumeID(args)}, nil
	case len(args) == 1 && !strings.HasPrefix(args[0], "-"):
		return reason, []string{"--", args[0]}, nil
	case len(args) == 2 && args[0] == "--":
		return reason, args, nil
	default:
		return "", nil, fmt.Errorf("%s。Claude 専用の引数は引き継げません。furu codex で Codex を起動してください", reason)
	}
}

func stdinIsTerminal() bool {
	stat, err := os.Stdin.Stat()
	return err == nil && stat.Mode()&os.ModeCharDevice != 0
}

func showCommit(commit commitcmd.Result) {
	switch commit.Source {
	case commitcmd.SourceAuto:
		fmt.Fprintf(os.Stderr, "furu: commit: %s (自動検知)\n", commit.Command)
	case commitcmd.SourceConfig:
		fmt.Fprintf(os.Stderr, "furu: commit: %s (設定)\n", commit.Command)
	default:
		fmt.Fprintln(os.Stderr, "furu: commit: git")
	}
}

func launchArgs(args []string) (claudeArgs []string, noUpdate, noPull bool) {
	for i, arg := range args {
		switch arg {
		case "--":
			return append(claudeArgs, args[i:]...), noUpdate, noPull
		case "--no-update":
			noUpdate = true
		case "--no-pull":
			noPull = true
		default:
			claudeArgs = append(claudeArgs, arg)
		}
	}
	return claudeArgs, noUpdate, noPull
}
