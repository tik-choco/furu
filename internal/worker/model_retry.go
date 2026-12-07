package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tik-choco/furu/internal/config"
)

type modelSelectionError struct{ backend, model string }

func (e *modelSelectionError) Error() string {
	return fmt.Sprintf("%s rejected model %q before starting work", e.backend, e.model)
}

// Codex can emit large tool output in JSON mode. Only keep the first MiB
// as potential pre-work evidence; truncated evidence can never permit retry.
type modelProof struct {
	buffer   bytes.Buffer
	overflow bool
}

func (p *modelProof) Write(data []byte) (int, error) {
	const limit = 1 << 20
	if !p.overflow && p.buffer.Len()+len(data) <= limit {
		_, _ = p.buffer.Write(data)
	} else {
		p.overflow = true
	}
	return len(data), nil
}

func (p *modelProof) Bytes() []byte { return p.buffer.Bytes() }

func joinNote(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "; " + b
}

func downshiftClaude(m config.Model) (config.Model, bool) {
	model := strings.ToLower(m.Model)
	switch {
	case strings.Contains(model, "fable"):
		m.Model = "opus"
	case strings.Contains(model, "opus"):
		m.Model = "sonnet"
	case strings.Contains(model, "sonnet"):
		m.Model = "haiku"
	default:
		return m, false
	}
	return m, true
}

// Require the explicitly reported zero token counters. Missing counters are
// not proof of no work; neither is a short duration or an empty stderr tail.
func zeroUsage(raw json.RawMessage, required ...string) bool {
	var usage map[string]json.RawMessage
	if json.Unmarshal(raw, &usage) != nil || usage == nil {
		return false
	}
	for _, key := range required {
		var n *float64
		if json.Unmarshal(usage[key], &n) != nil || n == nil || *n != 0 {
			return false
		}
	}
	// Also reject nonzero optional counters, including cache/thinking/tool usage.
	for key, value := range usage {
		if strings.Contains(key, "tokens") || key == "total_cost_usd" {
			var n float64
			if json.Unmarshal(value, &n) == nil && n != 0 {
				return false
			}
		}
		if key == "iterations" {
			var entries []json.RawMessage
			if json.Unmarshal(value, &entries) != nil || len(entries) != 0 {
				return false
			}
		}
		if key == "server_tool_use" || key == "cache_creation" || key == "output_tokens_details" {
			var counters map[string]float64
			if json.Unmarshal(value, &counters) != nil {
				return false
			}
			for _, count := range counters {
				if count != 0 {
					return false
				}
			}
		}
	}
	return true
}

type claudeResponse struct {
	Type              string                     `json:"type"`
	Result            string                     `json:"result"`
	IsError           bool                       `json:"is_error"`
	TerminalReason    string                     `json:"terminal_reason"`
	APIErrorType      string                     `json:"api_error_type"`
	NumTurns          *int                       `json:"num_turns"`
	DurationAPI       *int                       `json:"duration_api_ms"`
	Usage             json.RawMessage            `json:"usage"`
	ModelUsage        map[string]json.RawMessage `json:"modelUsage"`
	PermissionDenials []json.RawMessage          `json:"permission_denials"`
	Subagents         struct {
		Spawned int `json:"spawned"`
	} `json:"subagent_stats"`
}

func claudeResult(data []byte, runErr error) (string, bool, error) {
	var result claudeResponse
	if json.Unmarshal(data, &result) != nil || result.Type != "result" {
		if runErr != nil {
			return "", true, runErr
		}
		return "", true, errors.New("Claude returned no recognized JSON result")
	}
	if result.IsError {
		return "", true, fmt.Errorf("Claude reported error: %s", result.Result)
	}
	if runErr != nil {
		return "", true, runErr
	}
	return result.Result, true, nil
}

func modelRejected(backend, model string, stdout []byte, runErr error, agyStream bool) bool {
	switch backend {
	case "codex":
		return runErr != nil && codexRejected(model, stdout)
	case "claude":
		var r claudeResponse
		if json.Unmarshal(stdout, &r) != nil || r.Type != "result" || !r.IsError || r.TerminalReason != "api_error" ||
			r.NumTurns == nil || *r.NumTurns < 0 || *r.NumTurns > 1 || r.DurationAPI == nil || *r.DurationAPI != 0 ||
			r.ModelUsage == nil || len(r.ModelUsage) != 0 || len(r.PermissionDenials) != 0 || r.Subagents.Spawned != 0 ||
			!zeroUsage(r.Usage, "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation_input_tokens") {
			return false
		}
		if r.APIErrorType != "not_found_error" && r.APIErrorType != "permission_error" && r.APIErrorType != "invalid_request_error" {
			return false
		}
		msg := strings.ToLower(r.Result)
		selected, ok := strings.CutPrefix(msg, "there's an issue with the selected model (")
		if !ok {
			return false
		}
		selected, rest, ok := strings.Cut(selected, ")")
		if !ok || !strings.Contains(rest, "may not exist or you may not have access") {
			return false
		}
		model = strings.ToLower(model)
		if selected == model {
			return true
		}
		// A CLI may report a resolved ID after accepting a family alias.
		return (model == "opus" || model == "sonnet" || model == "haiku" || model == "fable") && strings.HasPrefix(selected, "claude-"+model+"-")
	case "agy":
		if agyStream {
			// Any step/progress event makes retry unsafe. A pre-invocation
			// rejection can be a bare result event, with no conversation.
			dec := json.NewDecoder(bytes.NewReader(stdout))
			var event struct {
				Event  string          `json:"event"`
				Result json.RawMessage `json:"result"`
			}
			if dec.Decode(&event) != nil || event.Event != "result" || dec.Decode(new(json.RawMessage)) != io.EOF {
				return false
			}
			stdout = event.Result
		}
		var r struct {
			Status        string            `json:"status"`
			Conversation  *string           `json:"conversation_id"`
			NumTurns      *int              `json:"num_turns"`
			Response      string            `json:"response"`
			Error         string            `json:"error"`
			Usage         json.RawMessage   `json:"usage"`
			DeniedActions []json.RawMessage `json:"denied_actions"`
		}
		if json.Unmarshal(stdout, &r) != nil || r.Status != "ERROR" || r.Conversation == nil || *r.Conversation != "" ||
			r.NumTurns == nil || *r.NumTurns != 0 || r.Response != "" || len(r.DeniedActions) != 0 ||
			!zeroUsage(r.Usage, "input_tokens", "output_tokens", "total_tokens") {
			return false
		}
		msg := strings.ToLower(r.Error)
		return strings.HasPrefix(msg, "invalid model selection (") && strings.Contains(msg, `--model "`+strings.ToLower(model)+`"`) &&
			(strings.Contains(msg, "not recognized as a known model") || strings.Contains(msg, "not available") || strings.Contains(msg, "not supported") || strings.Contains(msg, "not allowed"))
	}
	return false
}

func codexRejected(model string, data []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(data))
	match := func(msg string) bool {
		msg = strings.ToLower(msg)
		return msg == "the '"+strings.ToLower(model)+"' model is not supported when using codex with a chatgpt account."
	}
	failed := false
	for {
		var event struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct{ Type, Message string } `json:"item"`
		}
		if err := dec.Decode(&event); err != nil {
			return err == io.EOF && failed
		}
		if failed {
			return false
		}
		switch event.Type {
		case "thread.started", "turn.started":
		case "item.completed":
			// Observed catalog metadata warning before turn.started; not a
			// generated response or tool execution.
			if event.Item.Type != "error" || !strings.HasPrefix(event.Item.Message, "Model metadata for `"+model+"` not found. Defaulting to fallback metadata;") {
				return false
			}
		case "error":
			if !match(event.Message) {
				return false
			}
		case "turn.failed":
			if !match(event.Error.Message) {
				return false
			}
			failed = true
		default:
			return false // any item/tool/assistant/unknown event: no retry
		}
	}
}
