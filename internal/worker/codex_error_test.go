package worker

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestCodexFailureReason(t *testing.T) {
	const flagged = "This content was flagged for possible cybersecurity risk. dummy"
	for _, tc := range []struct {
		mode, reason string
		safety       bool
	}{
		{"codex-turn-failed", flagged, true},
		{"codex-turn-failed-large", flagged, true},
		{"codex-turn-failed-other", "stream disconnected before completion", false},
		{"codex-warning-only", "", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			got := testRunner(t, tc.mode).Run(context.Background(), Request{Task: "test", Tier: "normal", Backend: "auto"})
			_, body, _ := strings.Cut(got.Text, "\nworker failed (exit code 1)")
			want := "\n"
			if tc.reason != "" {
				want += "codex error: " + tc.reason + "\n"
			}
			if tc.safety {
				want += safetyRefusalNote + "\n"
			}
			want += "stderr:\nWARNING: approval dummy"
			if !got.IsError || body != want || strings.Contains(got.Text, "fallback:") {
				t.Fatalf("got %q, want body %q", got.Text, want)
			}
		})
	}
}

func TestCodexFailureStream(t *testing.T) {
	stream := `{"type":"error","message":"first"}` + "\n" +
		`{"type":"item.completed","item":{"type":"error","message":"nested"}}` + "\n" +
		`{"type":"item.completed","text":"` + strings.Repeat("x", 2*codexLineLimit) + `"}` + "\n" +
		"not JSON\n" +
		`{"type":"turn.failed","error":{"message":"最後"}}`
	for _, chunk := range []int{7, 32 * 1024, len(stream)} {
		var f codexFailure
		for rest := stream; rest != ""; {
			n := min(chunk, len(rest))
			if written, err := f.Write([]byte(rest[:n])); written != n || err != nil {
				t.Fatal(written, err)
			}
			rest = rest[n:]
		}
		exit := errors.New("exit")
		err := f.wrap(exit)
		var reported *codexError
		if !errors.As(err, &reported) || reported.message != "最後" || !errors.Is(err, exit) {
			t.Fatalf("chunk %d: %v", chunk, err)
		}
		if f.wrap(nil) != nil {
			t.Fatal("successful run became a failure")
		}
	}
	long := (&codexError{message: strings.Repeat("あ", codexMessageLimit), err: errors.New("exit")}).report()
	if len(long) > codexMessageLimit+100 || !strings.HasSuffix(long, "あ... (truncated)") {
		t.Fatalf("long message was not cut cleanly: %d bytes", len(long))
	}
}
