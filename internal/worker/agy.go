package worker

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tik-choco/furu/internal/config"
	"github.com/tik-choco/furu/internal/models"
)

func agyArgs(model config.Model, write bool, task string, extraDirs []string) []string {
	args := []string{"-p", task, "--output-format", "json"}
	return append(args, agyOptions(model, write, extraDirs)...)
}

func agyOptions(model config.Model, write bool, extraDirs []string) []string {
	args := []string{"--print-timeout", "0s", "--disable-slash-commands", "--sandbox"}
	if write {
		// Approve workspace edits and sandboxed terminal commands only.
		// Explicit deny/ask rules still apply; settings are session-local.
		args = append(args, "--mode", "accept-edits", "--settings", `{"toolPermission":"proceed-in-sandbox"}`)
	} else {
		args = append(args, "--mode", "plan")
	}
	for _, dir := range extraDirs {
		args = append(args, "--add-dir", dir)
	}
	args = append(args, "--model", model.Model)
	// Explicit variant IDs carry their own effort; a conflicting --effort
	// is a CLI error. For base IDs, use the independently configured effort.
	if _, effort := models.SplitAgyModel(model.Model); effort == "" && model.Effort != "" {
		args = append(args, "--effort", model.Effort)
	}
	return args
}

// Windows has a 32767 UTF-16 code unit command line limit. A conservative
// byte threshold leaves room for quoting, model/options and image directories.
// For longer prompts use agy's documented NDJSON stdin protocol instead.
func agyStreamTask(task string) bool {
	return len(task) > 14000 || strings.ContainsRune(task, '\x00')
}

func agyStreamInput(task string) string {
	message, _ := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": task}})
	return string(message) + "\n"
}

func agyStreamResult(data []byte, runErr error) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var final json.RawMessage
	for {
		var event struct {
			Event  string          `json:"event"`
			Result json.RawMessage `json:"result"`
		}
		if err := dec.Decode(&event); err != nil {
			if err == io.EOF {
				break
			}
			if runErr != nil {
				return "", runErr
			}
			return "", fmt.Errorf("decode agy stream: %w", err)
		}
		if event.Event == "result" {
			final = event.Result
		}
	}
	if final == nil {
		if runErr != nil {
			return "", runErr
		}
		return "", errors.New("agy stream missing final result")
	}
	return agyResult(final, runErr)
}

func agyResult(data []byte, runErr error) (string, error) {
	var result struct {
		Status        string  `json:"status"`
		Response      *string `json:"response"`
		Error         string  `json:"error"`
		DeniedActions []struct {
			Action      string `json:"action"`
			DisplayName string `json:"display_name"`
		} `json:"denied_actions"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		if runErr != nil {
			return "", runErr
		}
		return "", fmt.Errorf("decode agy result: %w", err)
	}
	if result.Status != "SUCCESS" {
		detail := result.Error
		if detail == "" && result.Response != nil {
			detail = *result.Response
		}
		message := fmt.Sprintf("agy reported status %q", result.Status)
		if runErr != nil {
			message += " (" + runErr.Error() + ")"
		}
		if detail != "" {
			message += ": " + detail
		}
		return "", errors.New(message)
	}
	if runErr != nil {
		return "", runErr
	}
	if result.Response == nil {
		return "", errors.New("agy result missing response")
	}
	report := *result.Response
	var denied []string
	for _, action := range result.DeniedActions {
		label := action.Action
		if action.DisplayName != "" {
			label += " (" + action.DisplayName + ")"
		}
		denied = append(denied, label)
	}
	if strings.TrimSpace(report) == "" {
		message := "agy returned an empty response"
		if len(denied) > 0 {
			return "", &agyDeniedError{message: message + "; denied actions: " + strings.Join(denied, ", ")}
		}
		return "", errors.New(message)
	}
	if len(denied) > 0 {
		report += "\n[furu] agy denied actions: " + strings.Join(denied, ", ")
	}
	return report, nil
}
