package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// agyBlockTTL is how long auto routing avoids agy after a sandbox denial.
const agyBlockTTL = time.Hour

const agySandboxHint = "agy terminal sandbox is unavailable, so its commands are denied; " +
	"on Ubuntu, add an AppArmor profile granting userns to agy"

// agyDeniedError means agy gave no answer because it was denied an action.
type agyDeniedError struct {
	message   string
	noSandbox bool // agy logged that no command could run in the sandbox
}

func (e *agyDeniedError) Error() string {
	if e.noSandbox {
		return e.message + "; " + agySandboxHint
	}
	return e.message
}

// markNoSandbox reads the agy log only for a denied run.
func markNoSandbox(err error, logPath string) {
	var denied *agyDeniedError
	if logPath == "" || !errors.As(err, &denied) {
		return
	}
	data, readErr := os.ReadFile(logPath)
	denied.noSandbox = readErr == nil && bytes.Contains(data, []byte("Terminal sandbox unavailable"))
}

// worktreeState fingerprints HEAD and every changed or untracked file. Ignored
// files are not covered. It fails outside a Git worktree.
func worktreeState(ctx context.Context, cwd string) (string, error) {
	git := func(dir string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", dir}, args...)...).Output()
	}
	out, err := git(cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root := string(bytes.TrimRight(out, "\r\n"))
	hash := sha256.New()
	// An unborn branch has no HEAD; the status below still covers its files.
	head, _ := git(root, "rev-parse", "HEAD")
	hash.Write(head)
	status, err := git(root, "status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames")
	if err != nil {
		return "", err
	}
	hash.Write(status)
	for _, entry := range bytes.Split(status, []byte{0}) {
		if len(entry) < 4 {
			continue
		}
		if info, err := os.Lstat(filepath.Join(root, string(entry[3:]))); err == nil {
			fmt.Fprintf(hash, "%d %d %s\x00", info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
	}
	return string(hash.Sum(nil)), nil
}

func (r *Runner) blockAgy(write bool) {
	r.agyBlocked[blockIndex(write)].Store(time.Now().Add(agyBlockTTL).UnixNano())
}

func (r *Runner) agyIsBlocked(write bool) bool {
	return time.Now().UnixNano() < r.agyBlocked[blockIndex(write)].Load()
}

func blockIndex(write bool) int {
	if write {
		return 1
	}
	return 0
}
