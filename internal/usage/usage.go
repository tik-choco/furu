// Package usage reads subscription usage through the official CLI interfaces.
package usage

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tik-choco/furu/internal/atomicfile"
	"github.com/tik-choco/furu/internal/cli"
)

const RefreshInterval = 2 * time.Minute
const MaxAge = 10 * time.Minute

type Window struct {
	Name     string    `json:"name"`
	Model    string    `json:"model,omitempty"`
	Used     float64   `json:"used_percent"`
	ResetsAt time.Time `json:"resets_at,omitempty"`
	// Set only on windows merged from an older /usage snapshot.
	observedAt time.Time
}

type Snapshot struct {
	ObservedAt      time.Time  `json:"observed_at"`
	LastAttemptAt   *time.Time `json:"last_attempt_at,omitempty"`
	Source          string     `json:"source"`
	Windows         []Window   `json:"windows,omitempty"`
	OrdinaryAllowed *bool      `json:"ordinary_allowed,omitempty"`
	Unavailable     bool       `json:"unavailable,omitempty"`
	Error           string     `json:"error,omitempty"`
}

func (s Snapshot) windowFresh(w Window, now time.Time) bool {
	observed := w.observedAt
	if observed.IsZero() {
		observed = s.ObservedAt
	}
	return !observed.IsZero() && now.Sub(observed) <= MaxAge && (w.ResetsAt.IsZero() || now.Before(w.ResetsAt))
}

func (s Snapshot) Pressure(model string, now time.Time) (used float64, known, blocked bool) {
	if s.ObservedAt.IsZero() || now.Sub(s.ObservedAt) > MaxAge || s.Error != "" {
		return
	}
	for _, w := range s.Windows {
		if !s.windowFresh(w, now) || w.Used < 0 || w.Used > 100 {
			continue
		}
		if w.Model == agyGeminiGroup || w.Model == agyThirdPartyGroup {
			if agyGroup(model) != w.Model {
				continue
			}
		} else if w.Model != "" && !strings.Contains(strings.ToLower(model), strings.ToLower(w.Model)) && !strings.HasSuffix(strings.ToLower(w.Model), "-"+strings.ToLower(model)) {
			continue
		}
		known = true
		if w.Used > used {
			used = w.Used
		}
		if w.Used >= 100 {
			blocked = true
		}
	}
	if s.OrdinaryAllowed != nil && !*s.OrdinaryAllowed {
		known, blocked = true, true
	}
	return
}

type Store struct {
	dir                      string
	command                  func(context.Context, string, ...string) (*exec.Cmd, error)
	claudeMu, codexMu, agyMu sync.Mutex
}

func New(configPath string) *Store {
	return &Store{dir: filepath.Join(filepath.Dir(configPath), "usage"), command: cli.Command}
}

func (s *Store) path(backend string) string {
	if backend == "agy" || backend == "agy-statusline" {
		return filepath.Join(s.dir, backend+"-"+cli.AgyProfileKey()+".json")
	}
	key := "CODEX_HOME"
	if backend == "claude" || backend == "claude-statusline" {
		key = "CLAUDE_CONFIG_DIR"
	}
	if dir := cli.ProfileDir(key); dir != "" {
		hash := sha256.Sum256([]byte(dir))
		backend += fmt.Sprintf("-%x", hash[:12])
	}
	return filepath.Join(s.dir, backend+".json")
}

func (s *Store) Read(backend string) Snapshot {
	probe := s.read(backend)
	if backend != "claude" && backend != "agy" {
		return probe
	}
	line := s.read(backend + "-statusline")
	preferLine := line.ObservedAt.After(probe.ObservedAt) || (probe.Error != "" && (backend == "claude" || !probe.Unavailable))
	if !line.ObservedAt.IsZero() && preferLine && line.Error == "" && time.Since(line.ObservedAt) < MaxAge {
		// A status-line payload can omit windows. Keep only missing
		// observations from a still-recent usage response.
		if probe.Error == "" && time.Since(probe.ObservedAt) < MaxAge {
			for _, w := range probe.Windows {
				match := false
				for _, current := range line.Windows {
					if current.Name == w.Name && current.Model == w.Model {
						match = true
						break
					}
				}
				if !match {
					w.observedAt = probe.ObservedAt
					line.Windows = append(line.Windows, w)
				}
			}
		}
		return line
	}
	return probe
}

func (s *Store) read(backend string) Snapshot {
	var snap Snapshot
	data, err := os.ReadFile(s.path(backend))
	if err == nil && json.Unmarshal(data, &snap) != nil {
		return Snapshot{}
	}
	return snap
}

func (s *Store) Save(backend string, snap Snapshot) error {
	data, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return atomicfile.Write(s.path(backend), append(data, '\n'))
}

// Refresh is best effort; an unavailable provider is not interpreted as 0% usage.
func (s *Store) Refresh(ctx context.Context, backend, path string, force bool) Snapshot {
	mu := &s.codexMu
	if backend == "claude" {
		mu = &s.claudeMu
	} else if backend == "agy" {
		mu = &s.agyMu
	}
	mu.Lock()
	defer mu.Unlock()
	previous := s.Read(backend)
	// Claude Code disallows nested sessions. Its status-line and the launching
	// furu process can supply usage without starting a nested Claude process.
	if backend == "claude" && os.Getenv("CLAUDECODE") != "" {
		return previous
	}
	lastProbe := s.read(backend)
	lastAttempt := lastProbe.ObservedAt
	if lastProbe.LastAttemptAt != nil {
		lastAttempt = *lastProbe.LastAttemptAt
	}
	resetPassed := false
	now := time.Now()
	for _, w := range lastProbe.Windows {
		if w.ResetsAt.After(lastAttempt) && !now.Before(w.ResetsAt) {
			resetPassed = true
			break
		}
	}
	if !force && !resetPassed && !lastAttempt.IsZero() && now.Sub(lastAttempt) < RefreshInterval {
		return previous
	}
	// Status-line updates do not refresh model-specific limits. Re-probe
	// before the last /usage observations expire, even with a fresh line.
	if !force && !resetPassed && backend == "claude" && previous.Source == "claude statusline" && now.Sub(previous.ObservedAt) < RefreshInterval &&
		lastProbe.Error == "" && !lastProbe.ObservedAt.IsZero() && now.Sub(lastProbe.ObservedAt) < MaxAge-RefreshInterval {
		return previous
	}
	var snap Snapshot
	var err error
	if backend == "agy" {
		snap, err = fetchAgy(ctx, path, s.command)
	} else if path == "" {
		err = fmt.Errorf("CLI not found on PATH")
	} else if backend == "claude" {
		snap, err = fetchClaude(ctx, path, s.command)
	} else {
		snap, err = fetchCodex(ctx, path, s.command)
	}
	if err != nil {
		if ctx.Err() != nil {
			return previous
		}
		// Another probe may have supplied newer observations while we ran.
		current := s.read(backend)
		if current.Error == "" && current.ObservedAt.After(lastProbe.ObservedAt) {
			return s.Read(backend)
		}
		attempted := time.Now()
		if backend == "claude" && current.Error == "" && !current.ObservedAt.IsZero() && attempted.Sub(current.ObservedAt) <= MaxAge {
			// Keep still-valid /usage windows without extending their lifetime.
			snap = current
			snap.LastAttemptAt = &attempted
		} else {
			snap = Snapshot{ObservedAt: attempted, Source: "probe", Error: err.Error(), Unavailable: errors.Is(err, errAgyUnavailable)}
		}
	}
	if saveErr := s.Save(backend, snap); saveErr != nil {
		return snap
	}
	if err != nil {
		return s.Read(backend)
	}
	return snap
}

func (s *Store) RefreshBoth(ctx context.Context, claude, codex string, force bool) (cl, cx Snapshot) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); cl = s.Refresh(ctx, "claude", claude, force) }()
	go func() { defer wg.Done(); cx = s.Refresh(ctx, "codex", codex, force) }()
	wg.Wait()
	return
}

// RefreshAll queries all three providers concurrently.
func (s *Store) RefreshAll(ctx context.Context, claude, codex, agy string, force bool) (cl, cx, ag Snapshot) {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); cl = s.Refresh(ctx, "claude", claude, force) }()
	go func() { defer wg.Done(); cx = s.Refresh(ctx, "codex", codex, force) }()
	go func() { defer wg.Done(); ag = s.Refresh(ctx, "agy", agy, force) }()
	wg.Wait()
	return
}

// Poll only while the parent furu session is active. Cancellation stops any
// in-flight CLI query; a fresh status line avoids redundant Claude queries.
func (s *Store) Poll(ctx context.Context, claude, codex, agy string) {
	ticker := time.NewTicker(RefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.RefreshAll(ctx, claude, codex, agy, false)
		}
	}
}

// Candidate's Unavailable flag is independent of usage freshness (e.g. a
// missing CLI or a failed start). Unknown quota does not mean exhausted.
type Candidate struct {
	Snapshot    Snapshot
	Model       string
	Unavailable bool
}

type candidateState struct {
	used            float64
	known, eligible bool
	exclusion       string
}

func evaluate(name string, c Candidate, now time.Time) candidateState {
	used, known, blocked := c.Snapshot.Pressure(c.Model, now)
	s := candidateState{used: used, known: known, eligible: true}
	if c.Unavailable || (c.Snapshot.Unavailable && now.Sub(c.Snapshot.ObservedAt) <= MaxAge) {
		s.eligible, s.exclusion = false, name+" unavailable"
	} else if blocked {
		s.eligible, s.exclusion = false, name+" usage exhausted"
	}
	return s
}

// ChooseAlternative balances the two non-Claude providers for orchestration.
func ChooseAlternative(codex, agy Candidate, now time.Time) (backend, reason string) {
	cx, ag := evaluate("codex", codex, now), evaluate("agy", agy, now)
	return balance(cx, ag)
}

func balance(cx, ag candidateState) (string, string) {
	switch {
	case !cx.eligible && !ag.eligible:
		return "", cx.exclusion + "; " + ag.exclusion
	case !cx.eligible:
		return "agy", cx.exclusion + "; agy eligible"
	case !ag.eligible:
		return "codex", ag.exclusion + "; Codex eligible"
	case cx.known && cx.used >= 85 && !ag.known:
		return "agy", fmt.Sprintf("Codex %.1f%% used; try available agy with unknown usage", cx.used)
	case !cx.known || !ag.known:
		return "codex", "usage unknown; default to Codex"
	}
	const agyPenalty = 15.0
	comparison := fmt.Sprintf("Codex score %.1f (%.1f%% used), agy score %.1f (%.1f%% used + %.0f preference penalty)", cx.used, cx.used, ag.used+agyPenalty, ag.used, agyPenalty)
	if ag.used+agyPenalty < cx.used {
		return "agy", comparison
	}
	return "codex", comparison
}

// Decide preserves Claude for the coordinator, and compares Codex and agy
// using their maximum applicable pressure, with a 15pt preference for Codex.
// A 5h bottleneck already contributes fully through the maximum.
func Decide(claude, codex, agy Candidate, now time.Time) (backend, reason string) {
	cl, cx, ag := evaluate("claude", claude, now), evaluate("codex", codex, now), evaluate("agy", agy, now)
	var excluded []string
	for _, c := range []candidateState{cx, ag, cl} {
		if !c.eligible {
			excluded = append(excluded, c.exclusion)
		}
	}
	withExclusions := func(s string) string {
		if len(excluded) != 0 {
			s += "; " + strings.Join(excluded, ", ")
		}
		return s
	}
	if !cx.eligible && !ag.eligible {
		if cl.eligible {
			return "claude", withExclusions("only Claude remains eligible")
		}
		return "", withExclusions("no eligible worker backend")
	}
	// Only spend Claude when EVERY eligible alternative is near its limit
	// and Claude has sufficient headroom compared with each.
	if cl.eligible && cl.known && cl.used <= 60 {
		spare := func(c candidateState) bool {
			return !c.eligible || (c.known && c.used >= 90 && c.used-cl.used >= 25)
		}
		if spare(cx) && spare(ag) {
			return "claude", withExclusions(fmt.Sprintf("other eligible workers near their limits; Claude has spare capacity (%.1f%% used)", cl.used))
		}
	}
	if !cx.eligible || !ag.eligible {
		if !cx.eligible {
			return "agy", withExclusions("reserve Claude for orchestration")
		}
		return "codex", withExclusions("reserve Claude for orchestration")
	}
	backend, reason = balance(cx, ag)
	return backend, withExclusions(reason + "; reserve Claude for orchestration")
}

func (s *Store) Summary(now time.Time) string {
	var lines []string
	for _, backend := range []string{"claude", "codex", "agy"} {
		snap := s.Read(backend)
		var parts []string
		if snap.Unavailable && now.Sub(snap.ObservedAt) <= MaxAge {
			parts = append(parts, "unavailable ("+snap.Error+")")
		} else if snap.Error != "" {
			parts = append(parts, "unknown ("+snap.Error+")")
		} else if snap.ObservedAt.IsZero() || now.Sub(snap.ObservedAt) > MaxAge {
			parts = append(parts, "unknown/stale")
		} else {
			for _, w := range snap.Windows {
				if !snap.windowFresh(w, now) {
					continue
				}
				item := fmt.Sprintf("%s %.1f%% used", w.Name, w.Used)
				if !w.ResetsAt.IsZero() {
					item += " (resets " + w.ResetsAt.Local().Format("01-02 15:04") + ")"
				}
				parts = append(parts, item)
			}
			if snap.OrdinaryAllowed != nil && !*snap.OrdinaryAllowed {
				parts = append(parts, "ordinary usage blocked")
			}
			if len(parts) == 0 {
				parts = append(parts, "unknown")
			}
		}
		lines = append(lines, backend+": "+strings.Join(parts, ", "))
	}
	return strings.Join(lines, "\n")
}

func (s *Store) Guidance(now time.Time) string {
	strategy := "切り出せる調査・実装・テストは mcp__furu__delegate を backend=auto で早めに委譲する。Claude の利用枠は計画・レビュー・統合のため温存し、Codex・agy・Claude worker の選択は利用枠に応じて furu に任せる。"
	if used, known, _ := s.Read("claude").Pressure("", now); known && used >= 70 {
		strategy = "Claude の利用枠が少ないため、直接調査・実装・テストを特に抑える。" + strategy
	}
	return "furu 利用枠（使用率。unknown は不明）:\n" + s.Summary(now) + "\n" + strategy
}

// AgyGuidance is cache-only, suitable for hooks that run before every model
// invocation. Avoid suggesting that agy has an independent orchestrator quota.
func (s *Store) AgyGuidance(now time.Time) string {
	return "furu 利用枠（使用率。unknown は不明）:\n" + s.Summary(now) +
		"\n切り出せる調査・実装・テストは furu MCP の delegate を backend=auto で委譲する。agy 司令塔と同じモデルグループの worker は利用枠を共有する。作業を小さく分け、必要最小限の入力で委譲し、計画・レビュー・統合の利用枠を残す。"
}

type Event struct {
	At        time.Time `json:"at"`
	Backend   string    `json:"backend"`
	Tier      string    `json:"tier"`
	Model     string    `json:"model"`
	ElapsedMS int64     `json:"elapsed_ms"`
	Failed    bool      `json:"failed"`
	Fallback  bool      `json:"fallback"`
	Reason    string    `json:"reason,omitempty"`
}

func (s *Store) Record(event Event) {
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	if os.MkdirAll(s.dir, 0700) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "delegates.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(data, '\n'))
}

func (s *Store) PrintStats(out io.Writer) {
	f, err := os.Open(filepath.Join(s.dir, "delegates.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			fmt.Fprintln(out, "delegate attempts: codex=0 claude=0 agy=0 unavailable=0 failures=0 fallbacks=0")
		}
		return
	}
	defer f.Close()
	d := bufio.NewScanner(f)
	counts := map[string]int{}
	failures, fallbacks := 0, 0
	for d.Scan() {
		var e Event
		if json.Unmarshal(d.Bytes(), &e) != nil {
			continue
		}
		counts[e.Backend]++
		if e.Failed {
			failures++
		}
		if e.Fallback {
			fallbacks++
		}
	}
	fmt.Fprintf(out, "delegate attempts: codex=%d claude=%d agy=%d unavailable=%d failures=%d fallbacks=%d\n", counts["codex"], counts["claude"], counts["agy"], counts["none"], failures, fallbacks)
}
