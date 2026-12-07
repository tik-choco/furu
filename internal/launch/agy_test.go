package launch

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tik-choco/furu/internal/commitcmd"
	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
)

func TestConfiguredAgyOrchestratorFallback(t *testing.T) {
	cfg := config.Defaults()
	cfg.OrchestratorAgy = config.Model{Model: "gemini-pro-orchestrator"}
	for _, tc := range []struct {
		catalog  models.AgyCatalog
		want     string
		fallback bool
	}{
		{models.AgyCatalog{IDs: []string{"gemini-pro-orchestrator-neon"}}, "gemini-pro-orchestrator-neon", true},
		{models.AgyCatalog{IDs: []string{"gemini-pro-orchestrator"}}, "gemini-pro-orchestrator", false},
		{models.AgyCatalog{}, "gemini-pro-orchestrator", false},
	} {
		got, note := configuredAgyModel(cfg, nil, func() models.AgyCatalog { return tc.catalog })
		if got.Model != tc.want || (note != "") != tc.fallback {
			t.Fatal(got, note)
		}
		args, err := prepareAgy(t.TempDir(), "furu", t.TempDir(), cfg, commitcmd.Result{}, got, nil)
		if err != nil || args[slices.Index(args, "--model")+1] != tc.want {
			t.Fatal(args, err)
		}
	}
	for _, args := range [][]string{{"--model", "gemini-pro-orchestrator"}, {"--model=gemini-pro-orchestrator"}} {
		_, note := configuredAgyModel(cfg, args, func() models.AgyCatalog { t.Fatal("probed catalog for explicit model"); return models.AgyCatalog{} })
		if note != "" {
			t.Fatal(note)
		}
	}
}

func TestPrepareAgy(t *testing.T) {
	cfg := config.Defaults()
	cfg.WorkerTimeoutMinutes = 12
	executable := filepath.Join(t.TempDir(), "space dir", "furu.exe")
	cwd := t.TempDir()
	t.Setenv("CODEX_HOME", "relative-profile")
	t.Setenv("GEMINI_API_KEY", "must-not-persist")
	dir := t.TempDir()
	user := []string{"-p", "test", "--output-format", "json"}
	args, err := prepareAgy(dir, executable, cwd, cfg, commitcmd.Result{}, cfg.OrchestratorAgy, user)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(args[:4], []string{"--add-dir", dir, "--agent", agyAgent}) ||
		!slices.Equal(args[len(args)-len(user):], user) ||
		args[slices.Index(args, "--model")+1] != "gemini-pro-orchestrator-neon" || slices.Contains(args, "--effort") {
		t.Fatal(args)
	}
	read := func(parts ...string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(append([]string{dir, ".agents"}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	var manifest map[string]string
	if err := json.Unmarshal(read("plugins", "furu", "plugin.json"), &manifest); err != nil || manifest["name"] != "furu" {
		t.Fatal(manifest, err)
	}
	var mcp struct {
		MCPServers map[string]struct {
			Command, CWD   string
			Args           []string
			Env            map[string]string
			Disabled       bool
			TimeoutSeconds int
		}
	}
	if err := json.Unmarshal(read("plugins", "furu", "mcp_config.json"), &mcp); err != nil {
		t.Fatal(err)
	}
	server := mcp.MCPServers["furu"]
	if server.Command != executable || server.CWD != cwd || server.Disabled || server.TimeoutSeconds != 780 ||
		!slices.Equal(server.Args, []string{"mcp"}) || server.Env["MCP_TOOL_TIMEOUT"] != "780000" ||
		!filepath.IsAbs(server.Env["CODEX_HOME"]) || server.Env["GEMINI_API_KEY"] != "" {
		t.Fatal("invalid session MCP configuration")
	}
	agent := string(read("agents", agyAgent+".md"))
	for _, part := range []string{"name: furu-orchestrator", "mainAgent: true", "subagent: false", "inheritMcp: true", "# System Prompt", "furu MCP の delegate", "agy の司令塔", "必要最小限"} {
		if !strings.Contains(agent, part) {
			t.Fatal("missing", part)
		}
	}
	var hooks map[string]map[string][]map[string]string
	if err := json.Unmarshal(read("hooks.json"), &hooks); err != nil {
		t.Fatal(err)
	}
	cmd := hooks["furu-context"]["PreInvocation"][0]["command"]
	encoded := base64.RawURLEncoding.EncodeToString([]byte(filepath.Join(dir, "hook-state")))
	if !strings.Contains(cmd, "agy-usage-hook "+encoded) || !strings.Contains(cmd, executable) {
		t.Fatal(cmd)
	}
	var s struct {
		StatusLine struct {
			Command string
			Enabled bool
			Stack   bool `json:"stack_with_default"`
		}
	}
	if err := json.Unmarshal([]byte(args[slices.Index(args, "--settings")+1]), &s); err != nil ||
		!s.StatusLine.Enabled || !s.StatusLine.Stack || s.StatusLine.Command != agyStatusLineCommand(executable) {
		t.Fatal(s, err)
	}
	if runtime.GOOS == "windows" && s.StatusLine.Command != "%FURU_AGY_STATUSLINE_COMMAND%" {
		t.Fatal("Windows statusline must expand the quoted executable via environment", s)
	}
}

func TestAgyAdaptiveAndOverrides(t *testing.T) {
	off := false
	for _, disabled := range []bool{true, false} {
		cfg := config.Defaults()
		cfg.UsageStatusLine = &off
		if disabled {
			cfg.AdaptiveDelegation = &off
		}
		dir := t.TempDir()
		user := []string{"--model", "gemini-4-neon-high"}
		args, err := prepareAgy(dir, "furu", dir, cfg, commitcmd.Result{}, cfg.OrchestratorAgy, user)
		if err != nil || slices.Contains(args, "--settings") || !slices.Equal(args[4:], user) {
			t.Fatal(args, err)
		}
		_, err = os.Stat(filepath.Join(dir, ".agents", "hooks.json"))
		if disabled && !os.IsNotExist(err) || !disabled && err != nil {
			t.Fatal("unexpected hook state", err)
		}
	}
}
