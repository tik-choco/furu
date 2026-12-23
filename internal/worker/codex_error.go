package worker

import (
	"bytes"
	"encoding/json"
	"strings"
)

const (
	codexLineLimit    = 1 << 20
	codexMessageLimit = 4 * 1024
)

const safetyRefusalNote = "note: this is a safety-check refusal by the model provider, not an approval, sandbox or configuration problem. " +
	"Sending the same task again, or changing write or tier, will not resolve it."

// codexError adds the reason Codex reported on stdout to a process failure.
type codexError struct {
	message string
	err     error
}

func (e *codexError) Error() string { return e.err.Error() + ": " + e.message }
func (e *codexError) Unwrap() error { return e.err }

func (e *codexError) report() string {
	message := e.message
	if len(message) > codexMessageLimit {
		message = strings.ToValidUTF8(message[:codexMessageLimit], "") + "... (truncated)"
	}
	message = "codex error: " + message
	if safetyRefusal(e.message) {
		message += "\n" + safetyRefusalNote
	}
	return message
}

// codex exec --json carries only the message, not codex_error_info (checked
// with codex-cli 0.179.0), so refusals are recognized by their known wording.
func safetyRefusal(message string) bool {
	message = strings.ToLower(message)
	for _, phrase := range []string{
		"flagged for possible cybersecurity risk",
		"flagged for possible biological risk",
		"misalignment policy violation",
		"rejected by the content policy",
	} {
		if strings.Contains(message, phrase) {
			return true
		}
	}
	return false
}

// codexFailure scans the JSONL stream for the last top-level error or
// turn.failed message. Unlike modelProof it covers the whole stream, holding
// one line at a time; overlong lines (large tool output) are skipped.
type codexFailure struct {
	line    []byte
	skip    bool
	message string
}

func (f *codexFailure) Write(data []byte) (int, error) {
	n := len(data)
	for {
		part, rest, found := bytes.Cut(data, []byte{'\n'})
		if f.skip || len(f.line)+len(part) > codexLineLimit {
			f.line, f.skip = f.line[:0], true
		} else {
			f.line = append(f.line, part...)
		}
		if !found {
			return n, nil
		}
		f.endLine()
		data = rest
	}
}

func (f *codexFailure) endLine() {
	var event struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if !f.skip && json.Unmarshal(f.line, &event) == nil {
		message := ""
		switch event.Type {
		case "error":
			message = event.Message
		case "turn.failed":
			message = event.Error.Message
		}
		if message = strings.TrimSpace(message); message != "" {
			f.message = message
		}
	}
	f.line, f.skip = f.line[:0], false
}

// wrap must be called after the process exits; it also reads a final line
// that has no newline.
func (f *codexFailure) wrap(err error) error {
	f.endLine()
	if err == nil || f.message == "" {
		return err
	}
	return &codexError{message: f.message, err: err}
}
