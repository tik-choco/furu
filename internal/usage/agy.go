package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	agyGeminiGroup     = "agy:gemini"
	agyThirdPartyGroup = "agy:3p"
)

func agyGroup(model string) string {
	model = strings.ToLower(model)
	switch {
	case strings.HasPrefix(model, "gemini-"):
		return agyGeminiGroup
	case strings.HasPrefix(model, "claude-"), strings.HasPrefix(model, "gpt-"):
		return agyThirdPartyGroup
	}
	return ""
}

var errAgyUnavailable = errors.New("agy unavailable")

func parseAgy(data []byte, now time.Time) (Snapshot, error) {
	var result struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct {
					Name    string `json:"name"`
					Buckets []struct {
						ID        string    `json:"id"`
						Window    string    `json:"window"`
						Remaining *float64  `json:"remaining_fraction"`
						Reset     time.Time `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return Snapshot{}, fmt.Errorf("decode agy usage: %w", err)
	}
	if result.Status != "SUCCESS" || result.Command.Name != "usage" {
		return Snapshot{}, errors.New("agy usage did not return a successful usage command")
	}
	s := Snapshot{ObservedAt: now, Source: "agy usage"}
	for _, group := range result.Command.Data.Groups {
		var model string
		switch strings.ToLower(group.Name) {
		case "gemini models":
			model = agyGeminiGroup
		case "claude and gpt models":
			model = agyThirdPartyGroup
		default:
			// Do not mistake an unknown group for shared quota.
			continue
		}
		for _, b := range group.Buckets {
			if b.Remaining == nil || *b.Remaining < 0 || *b.Remaining > 1 {
				continue
			}
			reset := b.Reset
			if reset.Equal(time.Unix(0, 0)) {
				reset = time.Time{}
			}
			name := b.ID
			if name == "" {
				name = group.Name + " " + b.Window
			}
			s.Windows = append(s.Windows, Window{Name: name, Model: model, Used: (1 - *b.Remaining) * 100, ResetsAt: reset})
		}
	}
	if len(s.Windows) == 0 {
		return Snapshot{}, errors.New("agy usage returned no recognized usage windows")
	}
	return s, nil
}

func fetchAgy(ctx context.Context, path string, command commandFunc) (Snapshot, error) {
	if path == "" {
		return Snapshot{}, fmt.Errorf("%w: CLI not found on PATH", errAgyUnavailable)
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd, err := command(ctx, path, "usage", "--json")
	if err != nil {
		return Snapshot{}, err
	}
	data, err := cmd.Output()
	// A logged-out CLI may exit before producing JSON. Check the error
	// diagnostic without storing raw logs or account details in the cache.
	var exit *exec.ExitError
	diagnostic := string(data)
	if errors.As(err, &exit) {
		diagnostic += string(exit.Stderr)
	}
	lower := strings.ToLower(diagnostic)
	if strings.Contains(lower, "not logged in") || strings.Contains(lower, "not signed in") ||
		strings.Contains(lower, "not logged into antigravity") ||
		strings.Contains(lower, "not authenticated") || strings.Contains(lower, "login required") ||
		strings.Contains(lower, "authentication required") || strings.Contains(lower, "please sign in to view account usage") {
		return Snapshot{}, fmt.Errorf("%w: not logged in; sign in with agy", errAgyUnavailable)
	}
	if ctx.Err() != nil {
		return Snapshot{}, ctx.Err()
	}
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return Snapshot{}, fmt.Errorf("%w: %v", errAgyUnavailable, err)
		}
		return Snapshot{}, fmt.Errorf("agy usage failed: %w", err)
	}
	return parseAgy(data, time.Now())
}

// ProbeAgy is also used for availability when adaptive delegation is disabled.
// A transient quota-query failure leaves capacity unknown, rather than zero.
func ProbeAgy(ctx context.Context, path string, command commandFunc) Snapshot {
	s, err := fetchAgy(ctx, path, command)
	if err != nil {
		return Snapshot{ObservedAt: time.Now(), Source: "probe", Error: err.Error(), Unavailable: errors.Is(err, errAgyUnavailable)}
	}
	return s
}
