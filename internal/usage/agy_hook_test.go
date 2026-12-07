package usage

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAgyHookCachedGuidance(t *testing.T) {
	now := time.Now()
	store := New(filepath.Join(t.TempDir(), "config.json"))
	if err := store.Save("agy", Snapshot{ObservedAt: now, Windows: []Window{{Name: "gemini-5h", Model: agyGeminiGroup, Used: 55}}}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	state := base64.RawURLEncoding.EncodeToString([]byte(dir))
	call := func(conversation, prompt string) string {
		t.Helper()
		var out bytes.Buffer
		in, _ := json.Marshal(map[string]any{
			"hookEventName": "PreInvocation", "conversationId": conversation, "lastUserInput": prompt,
			"invocationNum": 3, "initialNumSteps": 10,
		})
		if err := store.AgyHook(state, bytes.NewReader(in), &out, now); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	const prompt = "private user message"
	got := call("one", prompt)
	for _, want := range []string{"injectSteps", "systemMessage", "claude:", "codex:", "agy: gemini-5h 55.0% used", "agy 司令塔"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
	if strings.Contains(got, prompt) || strings.TrimSpace(call("one", prompt)) != "{}" {
		t.Fatal("repeated injection or prompt text exposed")
	}
	if !strings.Contains(call("one", "new request"), "injectSteps") ||
		!strings.Contains(call("two", prompt), "injectSteps") {
		t.Fatal("missed changed input or conversation")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil || len(data) != 64 || bytes.Contains(data, []byte(prompt)) {
			t.Fatal("invalid hook state")
		}
	}
	// The same Claude hook also displays agy.
	if !strings.Contains(store.Guidance(now), "agy: gemini-5h 55.0% used") {
		t.Fatal("Claude hook missing agy")
	}
	var status bytes.Buffer
	if err := store.AgyStatusLine(strings.NewReader(`{"model":{"id":"Orchestrator (Carbon)"},"quota":{}}`), &status, now); err != nil ||
		!strings.Contains(status.String(), "agy: gemini-5h 55.0% used") {
		t.Fatal(status.String(), err)
	}
}

func TestAgyStatusLineQuota(t *testing.T) {
	now := time.Now().UTC()
	store := New(filepath.Join(t.TempDir(), "config.json"))
	probe := Snapshot{ObservedAt: now.Add(-time.Minute), Source: "agy usage", Windows: []Window{
		{Name: "gemini-weekly", Model: agyGeminiGroup, Used: 10},
		{Name: "3p-5h", Model: agyThirdPartyGroup, Used: 100},
	}}
	if err := store.Save("agy", probe); err != nil {
		t.Fatal(err)
	}
	// A real agy 1.5.25 status-line payload includes named quota buckets
	// and a display model name, not a stable model ID. Buckets determine
	// the group independently of the active model.
	input := `{"model":{"id":"Gemini 4 Neon (High)","display_name":"Gemini 4 Neon (High)","effort":"high"},"quota":{
		"gemini-5h":{"remaining_fraction":0.25,"reset_time":"1970-01-01T00:00:00Z","reset_in_seconds":0},
		"gemini-weekly":{"remaining_fraction":0.9},
		"3p-weekly":{"remaining_fraction":0.4},
		"unknown":{"remaining_fraction":0},
		"3p-5h":{"remaining_fraction":1,"disabled":true}
	},"email":"private@example.invalid","lastUserInput":"private prompt"}`
	var out bytes.Buffer
	if err := store.AgyStatusLine(strings.NewReader(input), &out, now); err != nil {
		t.Fatal(err)
	}
	snap := store.Read("agy")
	if snap.Source != "agy statusline" || len(snap.Windows) != 4 {
		t.Fatal(snap)
	}
	if used, known, blocked := snap.Pressure("gemini-pro-orchestrator", now); math.Abs(used-75) > 1e-8 || !known || blocked {
		t.Fatal(used, known, blocked)
	}
	if used, known, blocked := snap.Pressure("claude-opus-5-5", now); used != 100 || !known || !blocked {
		t.Fatal("partial statusline lost third-party limit", used, known, blocked)
	}
	if !strings.Contains(out.String(), "agy: gemini-weekly") {
		t.Fatal(out.String())
	}
	line := store.read("agy-statusline")
	for _, w := range line.Windows {
		if !w.ResetsAt.IsZero() {
			t.Fatal("unexpected reset", w)
		}
	}
	data, err := os.ReadFile(store.path("agy-statusline"))
	if err != nil || bytes.Contains(data, []byte("private")) {
		t.Fatal("status line saved private metadata", err)
	}
	if err := store.AgyStatusLine(strings.NewReader(input), &out, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if !store.read("agy-statusline").ObservedAt.Equal(now) {
		t.Fatal("unchanged rapid statusline rewrote cache")
	}
	if err := store.AgyStatusLine(strings.NewReader(`{"quota":null}`), &out, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if !store.read("agy-statusline").ObservedAt.Equal(now) {
		t.Fatal("empty payload erased quota")
	}
}
