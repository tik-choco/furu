package config

import (
	"fmt"
	"slices"
	"strings"
)

// NormalizePlan accepts only known subscription labels, not arbitrary account
// metadata. Ambiguous tiers retain their conservative base weight.
func NormalizePlan(backend, value string) string {
	v := strings.NewReplacer(" ", "", "-", "", "_", "", "×", "x").Replace(strings.ToLower(strings.TrimSpace(value)))
	switch backend {
	case "claude":
		switch v {
		case "free", "pro", "max", "team", "enterprise", "ultra":
			return v
		case "max5", "max5x", "max100":
			return "max5"
		case "max20", "max20x", "max200":
			return "max20"
		case "teamstandard":
			return "team"
		case "teampremium":
			return "teampremium"
		}
	case "codex":
		switch v {
		case "free", "go", "plus", "pro", "business", "enterprise", "edu":
			return v
		case "prolite", "pro5", "pro5x", "pro100":
			return "prolite"
		case "pro20", "pro20x", "pro200":
			return "pro200"
		case "pro500":
			return "pro500"
		case "businessstandard", "team":
			return "business"
		case "businesspremium":
			return "businesspremium"
		}
	case "agy":
		v = strings.TrimPrefix(v, "googleai")
		switch v {
		case "free", "plus", "trial", "pro", "ultra", "enterprise":
			return v
		case "protrial":
			return "trial"
		case "ultra5", "ultra5x", "ultra100":
			return "ultra5"
		case "ultra20", "ultra20x", "ultra200":
			return "ultra20"
		}
	}
	return ""
}

// PlanCapacity is a routing heuristic, not a conversion between vendors' tokens.
// Unquantified organizational entitlements deliberately receive no large boost.
func PlanCapacity(backend, plan string) float64 {
	switch backend + ":" + NormalizePlan(backend, plan) {
	case "claude:free":
		return .2
	case "claude:ultra":
		return 10 // current Ultra: 10x Pro weekly, no 5h limit when verified
	case "claude:max", "claude:max5", "claude:teampremium", "agy:ultra", "agy:ultra5", "codex:prolite", "codex:pro":
		return 5
	case "claude:max20", "codex:pro200", "codex:pro500", "agy:ultra20":
		return 20
	case "claude:team":
		return 1.5
	case "codex:free", "codex:go", "agy:free", "agy:plus", "agy:trial":
		return .25
	case "codex:businesspremium":
		return 5 // conservative; actual entitlements vary
	default:
		return 1
	}
}

func LowPlan(backend, plan string) bool {
	switch backend + ":" + NormalizePlan(backend, plan) {
	case "claude:free", "claude:pro", "codex:free", "codex:go", "codex:plus", "agy:free", "agy:plus", "agy:trial":
		return true
	}
	return false
}

func (c Config) Plan(backend, detected string) (plan, source string, capacity float64) {
	if detected == "" {
		detected = c.DetectedPlans[backend]
	}
	plan = NormalizePlan(backend, detected)
	source = "detected"
	if configured := c.Plans[backend]; configured != "" {
		plan, source = NormalizePlan(backend, configured), "config"
	} else if plan == "" {
		source = "unknown"
	}
	capacity = PlanCapacity(backend, plan)
	if override := c.Capacity[backend]; override > 0 {
		capacity = override
	}
	return
}

// Remember each nonempty field separately (including values equal to defaults).
// The raw config editor already retains these sparse overrides on disk.
type explicitModel struct{ model, effort bool }

func (c *Config) remember(target, backend string, m Model) {
	if m.Model == "" && m.Effort == "" {
		return
	}
	if c.explicit == nil {
		c.explicit = make(map[string]explicitModel)
	}
	c.explicit[target+":"+backend] = explicitModel{m.Model != "", m.Effort != ""}
}

// OptimizedModel changes only defaults; explicit model and effort are independent.
func (c Config) OptimizedModel(target, backend, detected string) (Model, string) {
	m := c.Model(target, backend)
	plan, _, _ := c.Plan(backend, detected)
	if !LowPlan(backend, plan) {
		return m, ""
	}
	before := m
	ex := c.explicit[target+":"+backend]
	// Also respect callers constructing Config programmatically.
	def := Defaults().Model(target, backend)
	ex.model = ex.model || m.Model != def.Model
	ex.effort = ex.effort || m.Effort != def.Effort
	if !ex.model {
		switch backend {
		case "claude":
			// The orchestrator keeps Opus for planning and review quality;
			// only its effort is lowered below.
			if m.Model == "opus" && target != "orchestrator" {
				m.Model = "sonnet"
			}
		case "agy":
			// Free, Plus and ordinary trials expose Hydrogen, not Neon.
			if target == "orchestrator" {
				m = Model{Model: "gemini-hydrogen", Effort: m.Effort}
			} else if m.Model == "gemini-neon" {
				m.Model = "gemini-hydrogen"
			}
		}
	}
	if !ex.effort && target != "simple" {
		levels := []string{"low", "medium", "high", "xhigh", "max"}
		if i := slices.Index(levels, m.Effort); i > 0 {
			m.Effort = levels[i-1]
		}
		if backend == "agy" && target == "orchestrator" && !ex.model && m.Effort == "" {
			m.Effort = "medium"
		}
	}
	if m == before {
		return m, ""
	}
	return m, fmt.Sprintf("plan %s: %s/%s -> %s/%s", plan, before.Model, before.Effort, m.Model, m.Effort)
}
