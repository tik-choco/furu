package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tik-choco/furu/internal/cli"
	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
	"github.com/tik-choco/furu/internal/preflight"
	"github.com/tik-choco/furu/internal/usage"
)

type Request struct {
	Task    string
	Tier    string
	Write   bool
	CWD     string
	Backend string
	Images  []string
}

type Result struct {
	Text    string
	IsError bool
}

type Runner struct {
	cfg      config.Config
	lookPath func(string) (string, error)
	command  func(context.Context, string, ...string) (*exec.Cmd, error)
	usage    *usage.Store

	codexCache      probeCache[loginProbe]
	agyCache        probeCache[usage.Snapshot]
	cachePath       string
	catalogCache    probeCache[catalogProbe]
	agyCatalogCache probeCache[agyCatalogProbe]
	agyBlocked      [2]atomic.Int64 // indexed by blockIndex; Unix nanoseconds
}

type loginProbe struct{ path, reason string }
type catalogProbe struct {
	catalog models.Catalog
	err     error
}
type agyCatalogProbe struct {
	catalog models.AgyCatalog
	err     error
}
type probeEntry[T any] struct {
	ready   chan struct{}
	value   T
	expires time.Time
}
type probeCache[T any] struct {
	mu      sync.Mutex
	current *probeEntry[T]
}

// Share an in-flight probe without letting a cancelled delegate poison it.
// Expired successes and failures are rechecked instead of cached forever.
func (c *probeCache[T]) get(ctx context.Context, load func() (T, time.Duration)) (T, error) {
	c.mu.Lock()
	e := c.current
	if e != nil {
		select {
		case <-e.ready:
			if !time.Now().Before(e.expires) {
				e = nil
			}
		default:
		}
	}
	if e == nil {
		e = &probeEntry[T]{ready: make(chan struct{})}
		c.current = e
		go func(entry *probeEntry[T]) {
			value, ttl := load()
			entry.value = value
			entry.expires = time.Now().Add(ttl)
			close(entry.ready)
		}(e)
	}
	c.mu.Unlock()
	select {
	case <-e.ready:
		return e.value, ctx.Err()
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func New(cfg config.Config, cachePath string, stores ...*usage.Store) *Runner {
	r := &Runner{
		cfg: cfg, lookPath: exec.LookPath, command: cli.Command,
		cachePath: cachePath,
	}
	if cfg.AdaptiveEnabled() && len(stores) > 0 {
		r.usage = stores[0]
	}
	return r
}

func (r *Runner) Run(ctx context.Context, request Request) Result {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.WorkerTimeout())
	defer cancel()

	auto := request.Backend == "" || request.Backend == "auto"
	backend := request.Backend
	if auto {
		backend = "codex"
	}
	selected := make(map[string]config.Model)
	notes := make(map[string]string)
	selectModel := func(b string, snap usage.Snapshot) {
		m, note := r.cfg.OptimizedModel(request.Tier, b, snap.DetectedPlan(time.Now()))
		m, premium := r.cfg.GatePremium(b, m)
		selected[b], notes[b] = m, joinNote(note, premium)
	}
	for _, b := range []string{"claude", "codex", "agy"} {
		selectModel(b, usage.Snapshot{})
	}
	model := selected[backend]
	cwd := request.CWD
	if cwd == "" {
		cwd = "."
	}
	cwd, err := filepath.Abs(cwd)
	var extraDirs []string
	if err == nil {
		request.Images, extraDirs, err = resolveImages(cwd, request.Images)
	}

	var path, fallback, family, routing string
	candidates := map[string]usage.Candidate{
		"claude": {Model: selected["claude"].Model, Capacity: (usage.Snapshot{}).Capacity(r.cfg, "claude", time.Now())},
		"codex":  {Model: selected["codex"].Model, Capacity: (usage.Snapshot{}).Capacity(r.cfg, "codex", time.Now())},
		"agy":    {Model: selected["agy"].Model, Capacity: (usage.Snapshot{}).Capacity(r.cfg, "agy", time.Now())},
	}
	decide := func() (string, string) {
		return usage.Decide(candidates["claude"], candidates["codex"], candidates["agy"], time.Now())
	}
	var agyPath string
	if err == nil {
		var agyErr error
		agyPath, agyErr = r.lookPath("agy")
		if agyErr != nil {
			agyPath = ""
		}
		ag := candidates["agy"]
		ag.Unavailable = agyPath == ""
		if r.usage != nil {
			claudePath, claudeErr := r.lookPath("claude")
			if claudeErr != nil {
				claudePath = ""
			}
			codexPath, codexErr := r.lookPath("codex")
			if codexErr != nil {
				codexPath = ""
			}
			cl, cx, a := r.usage.RefreshAll(ctx, claudePath, codexPath, agyPath, false)
			now := time.Now()
			for b, snap := range map[string]usage.Snapshot{"claude": cl, "codex": cx, "agy": a} {
				selectModel(b, snap)
				candidates[b] = usage.Candidate{Snapshot: snap, Model: selected[b].Model, Capacity: snap.ModelCapacity(r.cfg, b, selected[b].Model, now)}
			}
			// Resolve catalog aliases before comparing model-specific windows.
			if auto && codexPath != "" && !cx.Unavailable {
				if catalog, _ := r.codexCatalog(ctx, codexPath); catalog.Available() {
					if m, _, _ := catalog.SelectCodex(selected["codex"]); m.Model != "" {
						c := candidates["codex"]
						c.Model = m.Model
						candidates["codex"] = c
					}
				}
			}
			ag = candidates["agy"]
			ag.Unavailable = agyPath == ""
			if agyPath != "" && !a.Unavailable && (auto || backend == "agy") {
				catalog, catalogErr := r.agyCatalog(ctx, agyPath)
				if catalogErr == nil {
					m, _ := catalog.Select(selected["agy"], false)
					ag.Model = m.Model
					ag.Unavailable = m.Model == ""
					ag.Capacity = a.ModelCapacity(r.cfg, "agy", m.Model, now)
				}
			}
		}
		if auto && r.agyIsBlocked(request.Write) {
			ag.Unavailable = true
		}
		candidates["agy"] = ag
		if auto {
			backend, routing = decide()
			if backend == "" {
				err = errors.New(routing)
				backend = "none"
			} else {
				model = selected[backend]
			}
		} else if backend == "agy" && agyPath == "" {
			err = errors.New("agy was not found on PATH")
		}
		if !auto {
			model = selected[backend]
		}
	}
	var report string
	var stderr tailBuffer
	for err == nil {
		var codexCatalog models.Catalog
		var agyCatalog models.AgyCatalog
		if backend == "codex" {
			var reason string
			path, reason, err = r.codex(ctx)
			if err == nil && reason == "" {
				var catalogErr error
				codexCatalog, catalogErr = r.codexCatalog(ctx, path)
				if ctx.Err() != nil {
					err = ctx.Err()
				} else {
					var note string
					model, family, note = codexCatalog.SelectCodex(model)
					if model.Model == "" {
						reason = note
						if catalogErr != nil {
							reason += ": " + catalogErr.Error()
						}
					} else {
						notes[backend] = joinNote(notes[backend], note)
					}
				}
			}
			if err == nil && reason != "" {
				err = errors.New(reason)
			}
		} else if backend == "agy" {
			path = agyPath
			if path == "" {
				err = errors.New("agy was not found on PATH")
			} else {
				snap := candidates["agy"].Snapshot
				if r.usage == nil && r.cfg.AdaptiveEnabled() {
					snap, err = r.agyCache.get(ctx, func() (usage.Snapshot, time.Duration) {
						return usage.ProbeAgy(context.Background(), agyPath, r.command), usage.RefreshInterval
					})
					c := candidates["agy"]
					c.Snapshot = snap
					candidates["agy"] = c
				}
				if err == nil && snap.Unavailable {
					err = errors.New(snap.Error)
				}
				if err == nil {
					agyCatalog, err = r.agyCatalog(ctx, path)
					if err == nil {
						original := selected[backend]
						var note string
						model, note = agyCatalog.Select(original, false)
						if model.Model == "" {
							err = errors.New(note)
						} else {
							notes[backend] = joinNote(notes[backend], note)
						}
						if models.IsAgyFamily(original.Model) && model.Model != original.Model && note == "" {
							family = original.Model
						}
					}
				}
			}
		} else {
			path, err = r.lookPath("claude")
			if err != nil {
				err = fmt.Errorf("claude unavailable: %w", err)
			}
		}
		var started bool
		if err == nil {
			if _, _, blocked := candidates[backend].Snapshot.Pressure(model.Model, time.Now()); blocked {
				err = fmt.Errorf("%s usage exhausted for %s", backend, model.Model)
			}
		}
		var before string
		if err == nil {
			// Files outside the worktree cannot be checked, so leave it empty.
			if auto && backend == "agy" && len(extraDirs) == 0 {
				before, _ = worktreeState(ctx, cwd)
			}
			report, started, err = r.run(ctx, backend, path, model, cwd, request, extraDirs, &stderr)
		}
		// Without a sandbox agy cannot run commands. If the worktree is also
		// unchanged, no work was done and another backend may take over.
		var denied *agyDeniedError
		if started && ctx.Err() == nil && errors.As(err, &denied) && denied.noSandbox {
			r.blockAgy(request.Write)
			if before != "" {
				if after, stateErr := worktreeState(ctx, cwd); stateErr == nil && after == before {
					started = false
				}
			}
		}
		// Besides the denial above, the only exception to no retry after start
		// is a structured, proven pre-work model rejection. Retry once within the same backend.
		var rejected *modelSelectionError
		if started && ctx.Err() == nil && errors.As(err, &rejected) {
			var next config.Model
			var ok bool
			switch backend {
			case "claude":
				next, ok = downshiftClaude(model)
			case "codex":
				next, ok = codexCatalog.DownshiftCodex(model)
			case "agy":
				next, ok = agyCatalog.DownshiftAgy(model)
			}
			if ok {
				if _, _, blocked := candidates[backend].Snapshot.Pressure(next.Model, time.Now()); !blocked {
					notes[backend] = joinNote(notes[backend], fmt.Sprintf("pre-work model rejection: %s -> %s (one retry)", model.Model, next.Model))
					model, family, stderr = next, "", tailBuffer{}
					report, _, err = r.run(ctx, backend, path, model, cwd, request, extraDirs, &stderr)
				}
			}
			break
		}
		// A worker that might have started work must never be run again.
		if err == nil || started || !auto || ctx.Err() != nil {
			break
		}
		failed := candidates[backend]
		failed.Unavailable = true
		candidates[backend] = failed
		other, reason := decide()
		if other == "" {
			err = fmt.Errorf("%w; %s", err, reason)
			break
		}
		if fallback != "" {
			fallback += "; "
		}
		fallback += err.Error()
		backend, model, family = other, selected[other], ""
		routing = reason
		stderr = tailBuffer{}
		err = nil
	}
	contextErr := ctx.Err()
	failed := err != nil || contextErr != nil
	if failed {
		report = failure(contextErr, err, stderr.data)
	}
	label := model.Model
	if family != "" {
		label += " (" + family + ")"
	}
	header := fmt.Sprintf("[furu] backend=%s model=%s effort=%s elapsed=%s\n",
		backend, label, model.Effort, time.Since(start).Round(time.Millisecond))
	if note := notes[backend]; note != "" {
		header += "model fallback: " + note + "\n"
	}
	if fallback != "" {
		header += "fallback: " + fallback + "\n"
	}
	if routing != "" {
		header += "routing: " + routing + "\n"
	}
	if r.usage != nil {
		reason := routing
		if fallback != "" {
			reason = fallback
		}
		if note := notes[backend]; note != "" {
			if reason != "" {
				reason += "; "
			}
			reason += note
		}
		r.usage.Record(usage.Event{At: start, Backend: backend, Tier: request.Tier, Model: model.Model, ElapsedMS: time.Since(start).Milliseconds(), Failed: failed, Fallback: fallback != "" || notes[backend] != "", Reason: reason})
	}
	return Result{Text: header + report, IsError: failed}
}

func resolveImages(cwd string, paths []string) (images, extraDirs []string, err error) {
	for _, path := range paths {
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("image not found: %s", path)
		}
		images = append(images, path)

		dir := filepath.Dir(path)
		rel, err := filepath.Rel(cwd, dir)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		if !slices.ContainsFunc(extraDirs, func(existing string) bool {
			if runtime.GOOS == "windows" {
				return strings.EqualFold(existing, dir)
			}
			return existing == dir
		}) {
			extraDirs = append(extraDirs, dir)
		}
	}
	return images, extraDirs, nil
}

func (r *Runner) codexCatalog(ctx context.Context, codexPath string) (models.Catalog, error) {
	probe, err := r.catalogCache.get(ctx, func() (catalogProbe, time.Duration) {
		catalog, _ := models.ReadCache(r.cachePath)
		var err error
		if !catalog.Fresh() {
			catalog, err = models.Refresh(r.cachePath, catalog, func() (models.Catalog, error) { return models.Fetch(codexPath, r.command) })
		}
		// A short process-local cache also allows a failed fetch to recover.
		return catalogProbe{catalog, err}, usage.RefreshInterval
	})
	if err != nil {
		return models.Catalog{}, err
	}
	return probe.catalog, probe.err
}

func (r *Runner) agyCatalog(ctx context.Context, path string) (models.AgyCatalog, error) {
	probe, err := r.agyCatalogCache.get(ctx, func() (agyCatalogProbe, time.Duration) {
		cachePath := models.AgyCachePath(r.cachePath)
		catalog, _ := models.ReadAgyCache(cachePath)
		var err error
		if !catalog.Fresh() {
			catalog, err = models.RefreshAgy(cachePath, catalog, func() (models.AgyCatalog, error) {
				return models.FetchAgy(path, r.command)
			})
		}
		return agyCatalogProbe{catalog, err}, usage.RefreshInterval
	})
	// A failed refresh keeps the previous catalog; no cached or live
	// catalog means selection simply uses the configured model.
	return probe.catalog, err
}

func (r *Runner) codex(ctx context.Context) (path, reason string, err error) {
	probe, err := r.codexCache.get(ctx, func() (loginProbe, time.Duration) {
		p, reason := r.probeCodex()
		return loginProbe{p, reason}, usage.RefreshInterval
	})
	return probe.path, probe.reason, err
}

func (r *Runner) probeCodex() (path, reason string) {
	path, err := r.lookPath("codex")
	if err != nil {
		return "", "codex was not found on PATH"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd, err := r.command(ctx, path, "login", "status")
	if err != nil {
		return "", fmt.Sprintf("codex login status could not run: %v", err)
	}
	out, err := cmd.CombinedOutput()
	if !preflight.CodexLoggedIn(string(out), err) {
		return "", "codex login status failed; run codex login"
	}
	return path, ""
}

func (r *Runner) run(ctx context.Context, backend, path string, model config.Model, cwd string, request Request, extraDirs []string, stderr *tailBuffer) (string, bool, error) {
	var args []string
	var stdout bytes.Buffer
	var proof modelProof
	var reason codexFailure
	var outputPath string
	var agyStream bool
	var agyLog string
	if backend == "codex" {
		file, err := os.CreateTemp("", "furu-codex-*.txt")
		if err != nil {
			return "", false, err
		}
		outputPath = file.Name()
		defer os.Remove(outputPath)
		if err := file.Close(); err != nil {
			return "", false, err
		}
		args = codexArgs(model, request.Write, cwd, outputPath, request.Images, extraDirs)
	} else if backend == "claude" {
		args = claudeArgs(model, request.Write, extraDirs)
	}
	task := request.Task
	if len(request.Images) > 0 {
		task += "\n\n## 添付画像\n- " + strings.Join(request.Images, "\n- ")
		if backend == "claude" {
			task += "\n各画像は Read ツールで開いて内容を確認すること。"
		} else if backend == "agy" {
			task += "\n各画像を開いて内容を確認すること。"
		}
	}
	if backend == "agy" {
		agyStream = agyStreamTask(task)
		if agyStream {
			args = append([]string{"--input-format", "stream-json", "--output-format", "stream-json"}, agyOptions(model, request.Write, extraDirs)...)
		} else {
			args = agyArgs(model, request.Write, task, extraDirs)
		}
		if file, err := os.CreateTemp("", "furu-agy-*.log"); err == nil {
			agyLog = file.Name()
			defer os.Remove(agyLog)
			file.Close()
			args = append(args, "--log-file", agyLog)
		}
	}
	cmd, err := r.command(ctx, path, args...)
	if err != nil {
		return "", false, err
	}
	cmd.Dir = cwd
	if backend != "agy" {
		cmd.Stdin = strings.NewReader(task)
	} else if agyStream {
		cmd.Stdin = strings.NewReader(agyStreamInput(task))
	}
	cmd.Stderr = stderr
	if backend == "codex" {
		cmd.Stdout = io.MultiWriter(&proof, &reason)
	} else {
		cmd.Stdout = &stdout
	}
	if err := cmd.Start(); err != nil {
		return "", false, err
	}
	err = cmd.Wait()
	evidence := stdout.Bytes()
	if backend == "codex" {
		evidence = proof.Bytes()
	}
	if ctx.Err() == nil && !proof.overflow && modelRejected(backend, model.Model, evidence, err, agyStream) {
		return "", true, &modelSelectionError{backend: backend, model: model.Model}
	}
	if backend == "agy" {
		if agyStream {
			report, err := agyStreamResult(stdout.Bytes(), err)
			markNoSandbox(err, agyLog)
			return report, true, err
		}
		report, err := agyResult(stdout.Bytes(), err)
		markNoSandbox(err, agyLog)
		return report, true, err
	}
	if backend == "claude" {
		return claudeResult(stdout.Bytes(), err)
	}
	if err := reason.wrap(err); err != nil {
		return "", true, err
	}
	report, err := os.ReadFile(outputPath)
	if err != nil {
		return "", true, fmt.Errorf("read codex final message: %w", err)
	}
	return string(report), true, nil
}

func codexArgs(model config.Model, write bool, cwd, output string, images, extraDirs []string) []string {
	args := []string{"exec"}
	for _, image := range images {
		args = append(args, "-i", image)
	}
	sandbox := "read-only"
	if write {
		sandbox = "workspace-write"
		for _, dir := range extraDirs {
			args = append(args, "--add-dir", dir)
		}
	}
	effort, _ := json.Marshal(model.Effort)
	return append(args, "-m", model.Model, "-c", "model_reasoning_effort="+string(effort),
		"-s", sandbox, "--skip-git-repo-check", "-C", cwd, "-o", output, "--json", "-")
}

func claudeArgs(model config.Model, write bool, extraDirs []string) []string {
	args := []string{"-p"}
	for _, dir := range extraDirs {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, "--model", model.Model, "--effort", model.Effort, "--output-format", "json")
	if write {
		return append(args, "--permission-mode", "acceptEdits")
	}
	return append(args, "--disallowedTools", "Edit,Write,NotebookEdit")
}

func failure(contextErr, err error, stderr []byte) string {
	var message string
	var exit *exec.ExitError
	switch contextErr {
	case context.DeadlineExceeded:
		message = "timeout"
	case context.Canceled:
		message = "cancelled"
	default:
		if errors.As(err, &exit) {
			message = fmt.Sprintf("worker failed (exit code %d)", exit.ExitCode())
		} else {
			message = err.Error()
		}
	}
	if contextErr != nil && errors.As(err, &exit) {
		message += fmt.Sprintf(" (exit code %d)", exit.ExitCode())
	}
	// Put the reported reason before stderr, which may hold only warnings.
	var reported *codexError
	if errors.As(err, &reported) {
		message += "\n" + reported.report()
	}
	if len(stderr) > 0 {
		message += "\nstderr:\n" + string(stderr)
	}
	return message
}

const stderrLimit = 4 * 1024

type tailBuffer struct {
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n >= stderrLimit {
		b.data = append(b.data[:0], p[n-stderrLimit:]...)
		return n, nil
	}
	if drop := len(b.data) + n - stderrLimit; drop > 0 {
		b.data = b.data[:copy(b.data, b.data[drop:])]
	}
	b.data = append(b.data, p...)
	return n, nil
}
