package usage

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tik-choco/furu/internal/atomicfile"
)

// AgyHook injects cache-only guidance when the conversation or the guidance
// changes. PreInvocation can run several times per user turn; injected
// system messages persist in history. Store only a digest, never prompt text.
func (s *Store) AgyHook(stateArg string, in io.Reader, out io.Writer, now time.Time) error {
	stateDir, err := base64.RawURLEncoding.DecodeString(stateArg)
	if err != nil || !filepath.IsAbs(string(stateDir)) {
		return fmt.Errorf("invalid agy hook state directory")
	}
	var payload struct {
		Event         string `json:"hookEventName"`
		Conversation  string `json:"conversationId"`
		LastUserInput string `json:"lastUserInput"`
	}
	if err := json.NewDecoder(io.LimitReader(in, 8<<20)).Decode(&payload); err != nil {
		return err
	}
	enc := json.NewEncoder(out)
	if payload.Event != "PreInvocation" {
		return enc.Encode(struct{}{})
	}
	guidance := s.AgyGuidance(now)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(payload.LastUserInput+"\x00"+guidance)))
	key := fmt.Sprintf("%x", sha256.Sum256([]byte(payload.Conversation)))
	path := filepath.Join(string(stateDir), key)
	prev, _ := os.ReadFile(path)
	if string(prev) == digest {
		return enc.Encode(struct{}{})
	}
	// A failed state write must not prevent providing the first guidance.
	_ = atomicfile.Write(path, []byte(digest))
	return enc.Encode(map[string]any{"injectSteps": []any{
		map[string]any{"systemMessage": map[string]string{"systemMessage": guidance}},
	}})
}

// AgyStatusLine ingests only quota fields from the agy 1.5.25 payload.
// It never starts a CLI probe or records conversation/account metadata.
func (s *Store) AgyStatusLine(in io.Reader, out io.Writer, now time.Time) error {
	var state struct {
		Quota map[string]json.RawMessage `json:"quota"`
	}
	if err := json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&state); err != nil {
		return err
	}
	snap := Snapshot{ObservedAt: now, Source: "agy statusline"}
	for _, name := range []string{"gemini-weekly", "gemini-5h", "3p-weekly", "3p-5h"} {
		var bucket struct {
			Remaining *float64  `json:"remaining_fraction"`
			Reset     time.Time `json:"reset_time"`
			Disabled  bool      `json:"disabled"`
		}
		raw, ok := state.Quota[name]
		if !ok || json.Unmarshal(raw, &bucket) != nil || bucket.Disabled ||
			bucket.Remaining == nil || *bucket.Remaining < 0 || *bucket.Remaining > 1 {
			continue
		}
		group := agyGeminiGroup
		if strings.HasPrefix(name, "3p-") {
			group = agyThirdPartyGroup
		}
		if bucket.Reset.Equal(time.Unix(0, 0)) {
			bucket.Reset = time.Time{}
		}
		snap.Windows = append(snap.Windows, Window{Name: name, Model: group, Used: (1 - *bucket.Remaining) * 100, ResetsAt: bucket.Reset})
	}
	if len(snap.Windows) != 0 {
		previous := s.read("agy-statusline")
		// Status lines can run several times a second. Avoid unnecessary
		// file writes for unchanged quotas, while keeping their age bounded.
		if now.Sub(previous.ObservedAt) >= RefreshInterval || !slices.Equal(previous.Windows, snap.Windows) {
			if err := s.Save("agy-statusline", snap); err != nil {
				return err
			}
		}
	}
	// agy supports multi-line status output. Keep the backends on separate
	// lines so narrow Windows terminals do not hide the agy row entirely.
	_, err := fmt.Fprintln(out, s.Summary(now))
	return err
}
