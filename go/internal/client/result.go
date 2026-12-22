package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// The "result" object of a status reply is the controller's stable view of a
// build (go/docs/REQUEST-API.md). The client's result output and the
// --result-file are that object plus "exit_code".

// statusResult is the decoded "result" object of a status reply for id.
func statusResult(raw []byte, id string) (map[string]any, error) {
	status, err := decodeObject(raw, "invalid controller response")
	if err != nil {
		return nil, err
	}
	result, ok := status["result"].(map[string]any)
	if !ok {
		return nil, invalidReply("the status reply has no result")
	}
	if result["request_id"] != id {
		return nil, invalidReply("service returned another request")
	}
	return result, nil
}

// resultJSON is the "result" object of a status reply with "exit_code"
// added: the code of buildExit, or null while the result is not settled.
// It keeps the service's key order and passes unknown fields through.
func resultJSON(raw []byte) ([]byte, error) {
	var status struct {
		Result json.RawMessage `json:"result"`
	}
	invalid := invalidReply("invalid controller response")
	if json.Unmarshal(raw, &status) != nil {
		return nil, invalid
	}
	value, err := decodeObject(status.Result, "invalid controller response")
	if err != nil {
		return nil, err
	}
	exit := "null"
	if code, done := buildExit(value); done {
		exit = strconv.Itoa(code)
	}
	body := bytes.TrimSpace(status.Result)
	body = body[: len(body)-1 : len(body)-1]
	if len(value) > 0 {
		body = append(body, ',')
	}
	return append(body, `"exit_code":`+exit+`}`...), nil
}

// result prints the result of a build.
func (c *cli) result(ctx context.Context, a *api, id string) (int, error) {
	raw, err := a.call(ctx, "GET", buildsPath+"/"+id, nil)
	if err != nil {
		return exitCode(err), err
	}
	if _, err := statusResult(raw, id); err != nil {
		return exitCode(err), err
	}
	out, err := resultJSON(raw)
	if err != nil {
		return exitCode(err), err
	}
	return exitOK, printRaw(c.env.stdout, out)
}

// writeResult replaces path with the result of the newest status reply.
func (c *cli) writeResult(path string) error {
	out, err := resultJSON(c.status)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	if err := printRaw(&b, out); err != nil {
		return err
	}
	if writeAtomic(path, b.Bytes(), ".result-") != nil {
		return fail("cannot write the result file")
	}
	return nil
}

// text is a short service text for a state line: a fixed controller text,
// without control characters, or "".
func text(value any) string {
	s, _ := value.(string)
	if len(s) > 200 {
		return ""
	}
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, s)
}

// stateText describes a build that has not settled: "queued (waiting for a
// preparation place)", "running; attempt 1".
func stateText(result map[string]any) string {
	state := word(result["state"])
	line := state
	if reason := text(result["blocked_reason"]); reason != "" {
		line += " (" + reason + ")"
	}
	if n, ok := integer(result["attempts"]); ok && n > 0 && !terminal(state) {
		line += fmt.Sprintf("; attempt %d", n)
	}
	if terminal(state) {
		line += "; the cache is not settled"
	}
	return line
}

// finalText describes a settled build: "ID: failed (build); attempt 1;
// start live; 2 workers; 41 remote jobs; exit 1".
func finalText(id string, result map[string]any, code int) string {
	head := word(result["state"])
	var why []string
	for _, key := range []string{"failure", "reason"} {
		if value, ok := result[key].(string); ok && wordPattern.MatchString(value) {
			why = append(why, value)
		}
	}
	if len(why) > 0 {
		head += " (" + strings.Join(why, ", ") + ")"
	}
	parts := []string{id + ": " + head}
	if n, ok := integer(result["attempts"]); ok && n > 0 {
		parts = append(parts, fmt.Sprintf("attempt %d", n))
	}
	if start, ok := result["start"].(string); ok && wordPattern.MatchString(start) {
		parts = append(parts, "start "+start)
	}
	if n, ok := integer(result["workers"]); ok {
		parts = append(parts, fmt.Sprintf("%d workers", n))
	}
	if n, ok := integer(result["remote_jobs"]); ok {
		parts = append(parts, fmt.Sprintf("%d remote jobs", n))
	}
	if result["retryable"] == true {
		parts = append(parts, "retryable")
	}
	return strings.Join(append(parts, fmt.Sprintf("exit %d", code)), "; ")
}
