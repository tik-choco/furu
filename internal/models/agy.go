package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tik-choco/furu/internal/atomicfile"
	"github.com/tik-choco/furu/internal/cli"
	"github.com/tik-choco/furu/internal/config"
)

// AgyCatalog is kept separately from Codex's cache: the two CLIs can be
// refreshed independently and may use different account profiles.
type AgyCatalog struct {
	FetchedAt time.Time `json:"fetched_at"`
	IDs       []string  `json:"ids"`
}

var agyGemini = regexp.MustCompile(`^gemini-([0-9]+(?:[.-][0-9]+)*)-([a-z]+)$`)
var agyClaude = regexp.MustCompile(`^claude-([a-z]+)-([0-9]+(?:[.-][0-9]+)*)$`)

func AgyFamilies() []string {
	return []string{"gemini-hydrogen", "gemini-neon", "gemini-carbon", "claude-sonnet", "claude-opus"}
}

func IsAgyFamily(value string) bool {
	return slices.Contains(AgyFamilies(), value)
}

// SplitAgyModel accepts an exact effort-specific ID as well as a base ID.
// Sending a conflicting --effort with a pinned variant is rejected by agy.
func SplitAgyModel(value string) (base, effort string) {
	for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
		if b, ok := strings.CutSuffix(value, "-"+level); ok {
			return b, level
		}
	}
	return value, ""
}

func (c AgyCatalog) Resolve(family string) (string, bool) {
	var best, version string
	for _, id := range c.IDs {
		base, _ := SplitAgyModel(id)
		var name, v string
		if m := agyGemini.FindStringSubmatch(base); m != nil {
			name, v = "gemini-"+m[2], m[1]
		} else if m := agyClaude.FindStringSubmatch(base); m != nil {
			name, v = "claude-"+m[1], m[2]
		}
		v = strings.ReplaceAll(v, "-", ".")
		if name == family && (best == "" || cli.CompareVersions(v, version) > 0) {
			best, version = base, v
		}
	}
	return best, best != ""
}

func (c AgyCatalog) Efforts(value string) ([]string, bool) {
	if IsAgyFamily(value) {
		var ok bool
		value, ok = c.Resolve(value)
		if !ok {
			return nil, false
		}
	}
	base, _ := SplitAgyModel(value)
	var efforts []string
	for _, id := range c.IDs {
		b, effort := SplitAgyModel(id)
		if b == base && effort != "" && !slices.Contains(efforts, effort) {
			efforts = append(efforts, effort)
		}
	}
	return efforts, len(efforts) != 0
}

func (c AgyCatalog) Label(value string) string {
	if !IsAgyFamily(value) {
		return value
	}
	if resolved, ok := c.Resolve(value); ok {
		return value + " → " + resolved
	}
	return value + " → ?"
}

// Select resolves agy's family aliases and checks the requested model/effort
// against the catalog. A base ID is valid when its effort variant is listed.
// With no catalog, pass the configured model through rather than guessing.
func (c AgyCatalog) Select(model config.Model, orchestrator bool) (config.Model, string) {
	original := model.Model
	if _, pinned := SplitAgyModel(original); pinned != "" {
		model.Effort = pinned
	}
	requestedEffort := model.Effort
	if len(c.IDs) == 0 {
		return model, ""
	}
	if IsAgyFamily(original) {
		if resolved, ok := c.Resolve(original); ok {
			model.Model = resolved
		}
	}
	_, hasVariants := c.Efforts(model.Model)
	if slices.Contains(c.IDs, model.Model) ||
		(model.Effort == "" && hasVariants) ||
		(model.Effort != "" && slices.Contains(c.IDs, model.Model+"-"+model.Effort)) {
		return model, ""
	}
	// Keep the requested family if only its effort is unavailable.
	if efforts, ok := c.Efforts(model.Model); ok && !IsAgyFamily(model.Model) {
		model.Effort = closestEffort(model.Effort, efforts)
		base, _ := SplitAgyModel(model.Model)
		model.Model = base + "-" + model.Effort
		if slices.Contains(c.IDs, model.Model) {
			return model, fmt.Sprintf("agy effort %q unavailable for %s; using %s", requestedEffort, original, model.Model)
		}
	}
	if orchestrator {
		model = config.Model{Model: config.Defaults().OrchestratorAgy.Model}
	} else {
		model.Model = "gemini-neon"
		if base, ok := c.Resolve(model.Model); ok {
			model.Model = base
			// Prefer the closest listed effort of the latest Neon family.
			if efforts, ok := c.Efforts(base); ok {
				levels := []string{"low", "medium", "high", "xhigh", "max"}
				wanted := slices.Index(levels, model.Effort)
				if wanted < 0 {
					wanted = slices.Index(levels, "high")
				}
				bestDistance := len(levels)
				for i, effort := range levels {
					distance := i - wanted
					if distance < 0 {
						distance = -distance
					}
					if slices.Contains(efforts, effort) && distance < bestDistance {
						model.Effort, bestDistance = effort, distance
					}
				}
				model.Model = base + "-" + model.Effort
			}
		}
	}
	// Neon may itself be unavailable (for example on free accounts). Only
	// return a cataloged alternative. Hydrogen is the baseline model.
	if !slices.Contains(c.IDs, model.Model) {
		if base, ok := c.Resolve("gemini-hydrogen"); ok {
			model.Model = base
			if efforts, ok := c.Efforts(base); ok {
				model.Effort = closestEffort(model.Effort, efforts)
				model.Model = base + "-" + model.Effort
			}
		}
	}
	if !slices.Contains(c.IDs, model.Model) {
		return config.Model{}, fmt.Sprintf("agy model %q is not in the catalog and no supported fallback is available", original)
	}
	return model, fmt.Sprintf("agy model %q is not in the catalog (requested effort %q); using %s (effort=%s)", original, requestedEffort, model.Model, model.Effort)
}

// DownshiftAgy prefers Neon for paid-model rejection, then Hydrogen when
// Neon itself was rejected. An unknown catalog is insufficient for a retry.
func (c AgyCatalog) DownshiftAgy(m config.Model) (config.Model, bool) {
	if len(c.IDs) == 0 {
		return m, false
	}
	base, _ := SplitAgyModel(m.Model)
	var alternatives []string
	switch {
	case strings.Contains(base, "hydrogen"):
		return m, false
	case strings.Contains(base, "neon"):
		alternatives = []string{"gemini-hydrogen"}
	default:
		alternatives = []string{"gemini-neon", "gemini-hydrogen"}
	}
	for _, family := range alternatives {
		if resolved, ok := c.Resolve(family); ok {
			next, _ := c.Select(config.Model{Model: resolved, Effort: m.Effort}, false)
			if next.Model != "" && next.Model != m.Model {
				return next, true
			}
		}
	}
	return m, false
}

func parseAgyCatalog(data []byte) (AgyCatalog, error) {
	var c AgyCatalog
	for _, line := range strings.Split(string(data), "\n") {
		id, label, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && id != "" && label != "" && !strings.ContainsAny(id, " \t\r") && !slices.Contains(c.IDs, id) {
			c.IDs = append(c.IDs, id)
		}
	}
	if len(c.IDs) == 0 {
		return AgyCatalog{}, errors.New("agy models returned no model IDs")
	}
	return c, nil
}

func FetchAgy(path string, command Command) (AgyCatalog, error) {
	if path == "" {
		return AgyCatalog{}, errors.New("agy was not found on PATH")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd, err := command(ctx, path, "models")
	if err != nil {
		return AgyCatalog{}, err
	}
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return AgyCatalog{}, ctx.Err()
	}
	if err != nil {
		return AgyCatalog{}, fmt.Errorf("agy models: %w", err)
	}
	return parseAgyCatalog(data)
}

func AgyCachePath(codexCachePath string) string {
	return filepath.Join(filepath.Dir(codexCachePath), "agy-models-"+cli.AgyProfileKey()+".json")
}

func ReadAgyCache(path string) (AgyCatalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AgyCatalog{}, err
	}
	var c AgyCatalog
	if err := json.Unmarshal(data, &c); err != nil {
		return AgyCatalog{}, err
	}
	if c.FetchedAt.IsZero() || len(c.IDs) == 0 {
		return AgyCatalog{}, errors.New("invalid agy models cache")
	}
	return c, nil
}

func (c AgyCatalog) Fresh() bool {
	return len(c.IDs) != 0 && !c.FetchedAt.IsZero() && time.Since(c.FetchedAt) < CacheLifetime
}

func RefreshAgy(path string, previous AgyCatalog, fetch func() (AgyCatalog, error)) (AgyCatalog, error) {
	c, err := fetch()
	if err != nil {
		return previous, err
	}
	c.FetchedAt = time.Now().UTC().Truncate(time.Second)
	data, err := json.Marshal(c)
	if err == nil {
		err = atomicfile.Write(path, append(data, '\n'))
	}
	return c, err
}
