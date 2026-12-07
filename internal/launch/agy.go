package launch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/tik-choco/furu/internal/cli"
	"github.com/tik-choco/furu/internal/commitcmd"
	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
)

const agyAgent = "furu-orchestrator"
const agyStatusLineEnv = "FURU_AGY_STATUSLINE_COMMAND"

// The plugin is discovered through --add-dir. Never install a global MCP
// server or edit the user's Antigravity settings.
func prepareAgy(dir, executable, cwd string, cfg config.Config, commit commitcmd.Result, model config.Model, userArgs []string) ([]string, error) {
	agents := filepath.Join(dir, ".agents")
	plugin := filepath.Join(agents, "plugins", "furu")
	agentDir := filepath.Join(agents, "agents")
	for _, path := range []string{plugin, agentDir} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return nil, err
		}
	}
	writeJSON := func(path string, value any) error {
		data, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(path, append(data, '\n'), 0600)
	}
	if err := writeJSON(filepath.Join(plugin, "plugin.json"), map[string]string{"name": "furu"}); err != nil {
		return nil, err
	}
	env := map[string]string{
		"MCP_TOOL_TIMEOUT": strconv.FormatInt(cfg.WorkerTimeout().Milliseconds()+time.Minute.Milliseconds(), 10),
	}
	for _, key := range mcpEnvVars {
		// Do not serialize API keys in a workspace plugin. The CLI process
		// inherits them from its parent, as with other launch paths.
		if key == "GEMINI_API_KEY" {
			continue
		}
		if value, ok := os.LookupEnv(key); ok {
			switch key {
			case "CODEX_HOME", "CLAUDE_CONFIG_DIR", "GOOGLE_APPLICATION_CREDENTIALS":
				value = cli.ProfileDir(key)
			}
			env[key] = value
		}
	}
	mcp := map[string]any{"mcpServers": map[string]any{"furu": map[string]any{
		"command": executable, "args": []string{"mcp"}, "env": env, "disabled": false,
		"cwd": cwd, "timeoutSeconds": int64(cfg.WorkerTimeout()/time.Second) + 60,
	}}}
	if err := writeJSON(filepath.Join(plugin, "mcp_config.json"), mcp); err != nil {
		return nil, err
	}
	agent := "---\nname: " + agyAgent + "\ndescription: Furu orchestrator\nmainAgent: true\nsubagent: false\ninheritMcp: true\n---\n# System Prompt\n" + agyOrchestratorPrompt(commit) + planGuidance(cfg, "agy") + "\n"
	if err := os.WriteFile(filepath.Join(agentDir, agyAgent+".md"), []byte(agent), 0600); err != nil {
		return nil, err
	}
	args := []string{"--add-dir", dir, "--agent", agyAgent}
	if cfg.AdaptiveEnabled() {
		// Use an encoded path so the command hook needs only one quoted
		// shell argument on Windows (the executable).
		state := base64.RawURLEncoding.EncodeToString([]byte(filepath.Join(dir, "hook-state")))
		hooks := map[string]any{"furu-context": map[string]any{"PreInvocation": []map[string]any{
			{"type": "command", "command": agyShellCommand(executable, "agy-usage-hook "+state)},
		}}}
		if err := writeJSON(filepath.Join(agents, "hooks.json"), hooks); err != nil {
			return nil, err
		}
		if cfg.StatusLineEnabled() {
			settings := map[string]any{"statusLine": map[string]any{
				"type": "command", "command": agyStatusLineCommand(executable),
				"enabled": true, "stack_with_default": true,
			}}
			data, err := json.Marshal(settings)
			if err != nil {
				return nil, err
			}
			args = append(args, "--settings", string(data))
		}
	}
	if !hasFlag(userArgs, "--model") && model.Model != "" {
		args = append(args, "--model", model.Model)
		// Orchestrator planner variants do not accept --effort; pinned
		// model IDs already contain the chosen effort.
		if _, pinned := models.SplitAgyModel(model.Model); pinned == "" && model.Effort != "" &&
			!strings.HasPrefix(model.Model, "gemini-pro-orchestrator") && !hasFlag(userArgs, "--effort") {
			args = append(args, "--effort", model.Effort)
		}
	}
	return append(args, userArgs...), nil
}

func agyShellCommand(executable, args string) string {
	if runtime.GOOS == "windows" {
		return "\"" + executable + "\" " + args
	}
	return "'" + strings.ReplaceAll(executable, "'", "'\"'\"'") + "' " + args
}

func agyStatusLineCommand(executable string) string {
	if runtime.GOOS == "windows" {
		// agy 1.5.25 escapes literal double quotes when invoking cmd /c
		// for its status line. A session-local environment expansion
		// avoids that escaping and handles executables with spaces.
		return "%" + agyStatusLineEnv + "%"
	}
	return agyShellCommand(executable, "agy-statusline")
}

// RunAgy starts a session-local agent and plugin, and removes them only after
// the process has exited. A handoff may specify a different working directory.
func RunAgy(agyPath string, cfg config.Config, commit commitcmd.Result, userArgs []string, workingDir ...string) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 1, err
	}
	executable, err = filepath.Abs(executable)
	if err != nil {
		return 1, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return 1, err
	}
	if len(workingDir) > 0 {
		cwd = workingDir[0]
	}
	model, note := configuredAgyModel(cfg, userArgs, func() models.AgyCatalog { return AgyCatalog(agyPath) })
	if note != "" {
		fmt.Fprintln(os.Stderr, "furu: warning:", note)
	}
	if model.Model == "" && !hasFlag(userArgs, "--model") {
		return 1, fmt.Errorf("agy: %s", note)
	}
	dir, err := os.MkdirTemp("", "furu-agy-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(dir)
	args, err := prepareAgy(dir, executable, cwd, cfg, commit, model, userArgs)
	if err != nil {
		return 1, err
	}
	cmd, err := cli.Command(context.Background(), agyPath, args...)
	if err != nil {
		return 1, err
	}
	cmd.Dir = cwd
	if runtime.GOOS == "windows" && cfg.AdaptiveEnabled() && cfg.StatusLineEnabled() {
		cmd.Env = append(cmd.Environ(), agyStatusLineEnv+"="+agyShellCommand(executable, "agy-statusline"))
	}
	return runInteractive(cmd)
}

func configuredAgyModel(cfg config.Config, args []string, catalog func() models.AgyCatalog) (config.Model, string) {
	if hasFlag(args, "--model") {
		return cfg.OrchestratorAgy, ""
	}
	model, note := cfg.OptimizedModel("orchestrator", "agy", "")
	model, fallback := catalog().Select(model, true)
	return model, strings.Trim(strings.Join([]string{note, fallback}, "; "), "; ")
}

// AgyCatalog shares the profile-scoped cache with workers/model commands.
// An unavailable catalog leaves configured models untouched.
func AgyCatalog(agyPath string) models.AgyCatalog {
	dir, err := os.UserConfigDir()
	if err != nil {
		catalog, _ := models.FetchAgy(agyPath, cli.Command)
		return catalog
	}
	path := models.AgyCachePath(models.CachePath(filepath.Join(dir, "furu", "config.json")))
	catalog, _ := models.ReadAgyCache(path)
	if !catalog.Fresh() {
		catalog, _ = models.RefreshAgy(path, catalog, func() (models.AgyCatalog, error) {
			return models.FetchAgy(agyPath, cli.Command)
		})
	}
	return catalog
}
