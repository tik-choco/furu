package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Command runs a path already resolved by exec.LookPath.
func Command(ctx context.Context, path string, args ...string) (*exec.Cmd, error) {
	cmd, err := command(ctx, path, args)
	if err != nil {
		return nil, err
	}
	// Workers may run in a different directory. Keep relative profile overrides
	// pointing at the same account as the usage and login probes.
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "GOOGLE_APPLICATION_CREDENTIALS"} {
		if dir := ProfileDir(key); dir != os.Getenv(key) {
			cmd.Env = append(cmd.Environ(), key+"="+dir)
		}
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

// AgyProfileKey separates caches by the home containing ~/.gemini and by
// authentication overrides. agy print mode has no profile-directory flag.
// Only a digest is persisted, never credential values.
func AgyProfileKey() string {
	home, _ := os.UserHomeDir()
	if abs, err := filepath.Abs(home); home != "" && err == nil {
		home = abs
	}
	hash := sha256.Sum256([]byte(home + "\x00" + os.Getenv("AGY_ADC_AUTH") + "\x00" +
		ProfileDir("GOOGLE_APPLICATION_CREDENTIALS") + "\x00" + os.Getenv("GEMINI_API_KEY")))
	return fmt.Sprintf("%x", hash[:12])
}

// ProfileDir resolves an explicitly configured CLI profile against furu's cwd.
// An empty value means the CLI's default profile.
func ProfileDir(key string) string {
	dir := os.Getenv(key)
	if dir != "" {
		if abs, err := filepath.Abs(dir); err == nil {
			return abs
		}
	}
	return dir
}
