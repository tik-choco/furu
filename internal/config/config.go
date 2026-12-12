package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Model struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type Tier struct {
	Codex  Model `json:"codex"`
	Claude Model `json:"claude"`
	Agy    Model `json:"agy"`
}

type Config struct {
	Orchestrator         Model           `json:"orchestrator"`
	OrchestratorAgy      Model           `json:"orchestrator_agy"`
	WorkerTimeoutMinutes int             `json:"worker_timeout_minutes"`
	Tiers                map[string]Tier `json:"tiers"`
	// CommitCommand selects auto-detection (empty or "auto"), plain "git",
	// or an explicit commit wrapper.
	CommitCommand      string             `json:"commit_command,omitempty"`
	GitSync            *bool              `json:"git_sync,omitempty"`
	AdaptiveDelegation *bool              `json:"adaptive_delegation,omitempty"`
	UsageStatusLine    *bool              `json:"usage_statusline,omitempty"`
	AllowPremiumModels *PremiumPolicy     `json:"allow_premium_models,omitempty"`
	Plans              map[string]string  `json:"plans,omitempty"`
	Capacity           map[string]float64 `json:"capacity,omitempty"`
	DetectedPlans      map[string]string  `json:"-"` // launch-time observations only
	explicit           map[string]explicitModel
}

func TierNames() []string {
	return []string{"simple", "normal", "hard", "very_hard"}
}

func Defaults() Config {
	return Config{
		Orchestrator:         Model{Model: "opus", Effort: "high"},
		OrchestratorAgy:      Model{Model: "gemini-pro-orchestrator-neon"},
		WorkerTimeoutMinutes: 30,
		Tiers: map[string]Tier{
			"simple": {
				Codex:  Model{Model: "terra", Effort: "medium"},
				Claude: Model{Model: "haiku", Effort: "max"},
				Agy:    Model{Model: "gemini-hydrogen", Effort: "low"},
			},
			"normal": {
				Codex:  Model{Model: "sol", Effort: "high"},
				Claude: Model{Model: "sonnet", Effort: "high"},
				Agy:    Model{Model: "gemini-neon", Effort: "high"},
			},
			"hard": {
				Codex:  Model{Model: "sol", Effort: "xhigh"},
				Claude: Model{Model: "opus", Effort: "medium"},
				Agy:    Model{Model: "gemini-neon", Effort: "xhigh"},
			},
			"very_hard": {
				Codex:  Model{Model: "sol", Effort: "xhigh"},
				Claude: Model{Model: "opus", Effort: "high"},
				Agy:    Model{Model: "gemini-neon", Effort: "xhigh"},
			},
		},
	}
}

func (c Config) WorkerTimeout() time.Duration {
	return time.Duration(c.WorkerTimeoutMinutes) * time.Minute
}

// GitSyncEnabled reports whether launch should sync the current work tree.
func (c Config) GitSyncEnabled() bool {
	return c.GitSync == nil || *c.GitSync
}

func (c Config) AdaptiveEnabled() bool   { return c.AdaptiveDelegation == nil || *c.AdaptiveDelegation }
func (c Config) StatusLineEnabled() bool { return c.UsageStatusLine == nil || *c.UsageStatusLine }

const (
	premiumAstra = "astra"
	premiumFable = "fable"
)

// PremiumPolicy stores a boolean or an explicit list of premium model families.
// A nil families slice indicates the boolean form.
type PremiumPolicy struct {
	all      bool
	families []string
}

func (p *PremiumPolicy) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true", "false":
		*p = PremiumPolicy{all: string(data) == "true"}
		return nil
	}
	var families []string
	if err := json.Unmarshal(data, &families); err != nil || families == nil {
		return fmt.Errorf("allow_premium_models must be a boolean or an array of family names (%s, %s)", premiumAstra, premiumFable)
	}
	for _, family := range families {
		if !strings.EqualFold(family, premiumAstra) && !strings.EqualFold(family, premiumFable) {
			return fmt.Errorf("allow_premium_models: unknown family %q (valid values: %s, %s)", family, premiumAstra, premiumFable)
		}
	}
	*p = PremiumPolicy{families: families}
	return nil
}

func (p PremiumPolicy) MarshalJSON() ([]byte, error) {
	if p.families != nil {
		return json.Marshal(p.families)
	}
	return json.Marshal(p.all)
}

func (c Config) PremiumAllowed(family string) bool {
	policy := c.AllowPremiumModels
	if policy == nil {
		return false
	}
	for _, allowed := range policy.families {
		if strings.EqualFold(family, allowed) {
			return true
		}
	}
	return policy.all
}

// PremiumAlternative returns the premium family and its fallback for a model ID.
// The alternative is a family so it can track the current model version.
func PremiumAlternative(backend, id string) (family, alternative string) {
	id = strings.ToLower(id)
	switch {
	case backend == "codex" && strings.Contains(id, premiumAstra):
		return premiumAstra, "sol"
	case backend == "claude" && strings.Contains(id, premiumFable):
		return premiumFable, "opus"
	default:
		return "", ""
	}
}

func (c Config) GatePremium(backend string, model Model) (Model, string) {
	if family, alternative := PremiumAlternative(backend, model.Model); family != "" && !c.PremiumAllowed(family) {
		reason := fmt.Sprintf("%s (premium: not allowed → %s)", model.Model, alternative)
		model.Model = alternative
		return model, reason
	}
	return model, ""
}

func Load() (Config, string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return Config{}, "", fmt.Errorf("find config directory: %w", err)
	}
	path := filepath.Join(dir, "furu", "config.json")
	cfg, err := loadFile(path)
	return cfg, path, err
}

func (c Config) Model(target, backend string) Model {
	if target == "orchestrator" {
		if backend == "agy" {
			return c.OrchestratorAgy
		}
		return c.Orchestrator
	}
	tier := c.Tiers[target]
	if backend == "codex" {
		return tier.Codex
	}
	if backend == "agy" {
		return tier.Agy
	}
	return tier.Claude
}

func loadFile(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Defaults(), nil
	}
	if err != nil {
		return Config{}, err
	}
	return decode(path, data)
}

func decode(path string, data []byte) (Config, error) {
	cfg := Defaults()
	var overrides *struct {
		Orchestrator         Model              `json:"orchestrator"`
		OrchestratorAgy      Model              `json:"orchestrator_agy"`
		WorkerTimeoutMinutes *int               `json:"worker_timeout_minutes"`
		Tiers                map[string]Tier    `json:"tiers"`
		CommitCommand        string             `json:"commit_command"`
		GitSync              *bool              `json:"git_sync"`
		AdaptiveDelegation   *bool              `json:"adaptive_delegation"`
		UsageStatusLine      *bool              `json:"usage_statusline"`
		AllowPremiumModels   *PremiumPolicy     `json:"allow_premium_models"`
		Plans                map[string]string  `json:"plans"`
		Capacity             map[string]float64 `json:"capacity"`
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&overrides); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if overrides == nil {
		return Config{}, fmt.Errorf("%s: config must be a JSON object", path)
	}
	if err := decoder.Decode(new(json.RawMessage)); err != io.EOF {
		if err == nil {
			err = errors.New("expected a single JSON object")
		}
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}

	if minutes := overrides.WorkerTimeoutMinutes; minutes != nil {
		const maxMinutes = (1<<63 - 1) / int64(time.Minute)
		if *minutes <= 0 || int64(*minutes) > maxMinutes {
			return Config{}, fmt.Errorf("%s: worker_timeout_minutes must be between 1 and %d", path, maxMinutes)
		}
		cfg.WorkerTimeoutMinutes = *minutes
	}
	cfg.Orchestrator.merge(overrides.Orchestrator)
	cfg.OrchestratorAgy.merge(overrides.OrchestratorAgy)
	cfg.remember("orchestrator", "claude", overrides.Orchestrator)
	cfg.remember("orchestrator", "agy", overrides.OrchestratorAgy)
	cfg.CommitCommand = overrides.CommitCommand
	cfg.GitSync = overrides.GitSync
	cfg.AdaptiveDelegation = overrides.AdaptiveDelegation
	cfg.UsageStatusLine = overrides.UsageStatusLine
	cfg.AllowPremiumModels = overrides.AllowPremiumModels
	for backend, plan := range overrides.Plans {
		if NormalizePlan(backend, plan) == "" {
			return Config{}, fmt.Errorf("%s: unknown plans.%s %q", path, backend, plan)
		}
	}
	for backend, capacity := range overrides.Capacity {
		if (backend != "claude" && backend != "codex" && backend != "agy") || capacity <= 0 || capacity > 1e6 {
			return Config{}, fmt.Errorf("%s: capacity.%s must be positive and at most 1000000 for a known backend", path, backend)
		}
	}
	cfg.Plans, cfg.Capacity = overrides.Plans, overrides.Capacity
	for name, override := range overrides.Tiers {
		tier := cfg.Tiers[name]
		tier.Codex.merge(override.Codex)
		tier.Claude.merge(override.Claude)
		tier.Agy.merge(override.Agy)
		cfg.remember(name, "codex", override.Codex)
		cfg.remember(name, "claude", override.Claude)
		cfg.remember(name, "agy", override.Agy)
		cfg.Tiers[name] = tier
	}
	return cfg, nil
}

func (m *Model) merge(override Model) {
	if override.Model != "" {
		m.Model = override.Model
	}
	if override.Effort != "" {
		m.Effort = override.Effort
	}
}
