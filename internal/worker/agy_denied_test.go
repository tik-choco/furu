package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgySandboxDenial(t *testing.T) {
	for _, tc := range []struct {
		name, mode, backend string
		git, fallback       bool
		blocked             bool
	}{
		{"unchanged worktree", "agy-denied", "auto", true, true, true},
		{"edited worktree", "agy-denied-edit", "auto", true, false, true},
		{"not a worktree", "agy-denied", "auto", false, false, true},
		{"sandbox available", "agy-denied-sandboxed", "auto", true, false, false},
		{"explicit agy", "agy-denied", "agy", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.git {
				if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v: %s", err, out)
				}
			}
			r := testRunner(t, tc.mode)
			enableAgy(r)
			setThreeUsage(t, r, 70, 100, 5)
			request := Request{Task: "test", Tier: "normal", Backend: tc.backend, CWD: dir, Write: true}
			got := r.Run(context.Background(), request)
			want := "backend=agy "
			if tc.fallback {
				want = "backend=claude "
			}
			if got.IsError == tc.fallback || !strings.Contains(got.Text, want) || !strings.Contains(got.Text, "denied actions: command (Bash)") ||
				strings.Contains(got.Text, "AppArmor") != tc.blocked {
				t.Fatal(got)
			}
			if r.agyIsBlocked(true) != tc.blocked || r.agyIsBlocked(false) {
				t.Fatal("wrong blocked state")
			}
			if !tc.blocked || tc.backend != "auto" {
				return
			}
			// The next auto request avoids agy; read-only requests may still use it.
			if got = r.Run(context.Background(), request); got.IsError || !strings.Contains(got.Text, "backend=claude ") || strings.Contains(got.Text, "fallback:") {
				t.Fatal(got)
			}
			r.agyBlocked[blockIndex(true)].Store(time.Now().Add(-time.Second).UnixNano())
			if r.agyIsBlocked(true) {
				t.Fatal("block did not expire")
			}
		})
	}
}

func TestWorktreeState(t *testing.T) {
	dir := t.TempDir()
	if _, err := worktreeState(context.Background(), dir); err == nil {
		t.Fatal("expected an error outside a worktree")
	}
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	state := func() string {
		s, err := worktreeState(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	write := func(text string) {
		if err := os.WriteFile(filepath.Join(dir, "日本語 file"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	empty := state()
	write("a")
	first := state()
	if first == empty || first != state() {
		t.Fatal("untracked file was not detected consistently")
	}
	write("longer")
	if state() == first {
		t.Fatal("content change was not detected")
	}
}
