package checks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Function is the contract every check implements. The map must carry a
// "result" — either a bool, or an HTTP-style status code — and may carry an
// "error" or "message" string explaining a failure.
type Function func() map[string]interface{}

type check struct {
	name     string
	function Function
}

var checks []check

// verdict is the wire contract the LMS grades on. It is deliberately the shape
// lms-task-service's check.EvaluateCheckOutput already parses, so an external
// check is indistinguishable from an in-lab one to the grader.
type verdict struct {
	Checks []checkResult `json:"checks"`
}

// checkResult mirrors lms-task-service's check.Check, including its two
// distinct failure fields:
//
//   - Message is addressed to the STUDENT: guidance on a genuine failure.
//   - Error is addressed to the MENTOR: the check could not be evaluated at
//     all — a missing token, a rate limit, an unreachable host.
//
// Conflating them is the inversion check.Check's own comment warns about: a
// missing netstat once told a student they had failed because the mentor chose
// a Debian image. Passed is a pointer so it can be OMITTED on an errored
// check, which by definition reached no verdict — EvaluateCheckOutput reads
// error before passed for exactly that reason.
type checkResult struct {
	Name    string `json:"name"`
	Passed  *bool  `json:"passed,omitempty"`
	Message string `json:"message,omitempty"`
	Error   string `json:"error,omitempty"`
}

// NewCheck registers a check. Its announcement goes to stderr: stdout is
// reserved for the verdict.
func NewCheck(name string, function Function) {
	fmt.Fprintln(os.Stderr, "New check: "+name)
	checks = append(checks, check{name: name, function: function})
}

// callbackTimeout bounds the delivery POST. The original used
// http.DefaultClient, which has none, so a callback that accepted the
// connection and never answered hung the check indefinitely.
const callbackTimeout = 30 * time.Second

func defaultClient() *http.Client { return &http.Client{Timeout: callbackTimeout} }

// RegisterChecks runs the check named by CHECK_ACTION, writes its verdict to
// stdout, and exits non-zero if the check could not be run or its verdict
// could not be delivered.
//
// The exit status matters: the original returned 0 when CHECK_ACTION matched
// nothing, so a typo was indistinguishable from a check that ran and passed.
func RegisterChecks() {
	if err := run(os.Stdout, os.Stderr, checks, os.Getenv, defaultClient()); err != nil {
		fmt.Fprintln(os.Stderr, "check failed: "+err.Error())
		os.Exit(1)
	}
}

// run is RegisterChecks with its I/O, registry, environment and HTTP client
// injected, so every branch is reachable from a test.
//
// stdout carries the verdict and nothing else — a caller parses it, and the
// original interleaved narration with the payload on the same stream. Every
// human-readable line goes to stderr, the same split lab/check uses.
func run(stdout, stderr io.Writer, registry []check, getenv func(string) string, client *http.Client) error {
	action := getenv("CHECK_ACTION")
	_, _ = fmt.Fprintln(stderr, "registering checks")

	var fn Function
	for _, c := range registry {
		if c.name == action {
			fn = c.function
			break
		}
	}
	if fn == nil {
		// No verdict on stdout, deliberately. A misconfigured action is an
		// error state, not a failed check; an empty stdout makes the grader
		// report an error rather than recording a student failure.
		return fmt.Errorf("no check named %q is registered", action)
	}

	_, _ = fmt.Fprintln(stderr, "performing check: "+action)
	raw := fn()

	// Echo the handler's full output to stderr for diagnostics. The verdict
	// carries only name/passed/message, so this is where the detail lives —
	// and marshalling it here is what catches a handler returning something
	// unencodable, which the original discarded with `postBody, _ :=`.
	diag, err := json.Marshal(raw)
	if err != nil {
		return fmt.Errorf("check %q returned an unmarshalable result: %w", action, err)
	}
	_, _ = fmt.Fprintln(stderr, "check returned: "+string(diag))

	result, err := interpret(action, raw)
	if err != nil {
		return fmt.Errorf("check %q: %w", action, err)
	}

	body, err := writeVerdict(stdout, result)
	if err != nil {
		return err
	}

	url := getenv("CHECK_CALLBACK_URL")
	if url == "" {
		_, _ = fmt.Fprintln(stderr, "no CHECK_CALLBACK_URL set; verdict left on stdout only")
		return nil
	}
	return deliver(stderr, client, url, body)
}

// interpret maps a handler's map onto one check result.
//
// An "error" wins outright: it means no verdict could be reached, so the
// result carries the error and no passed field. Otherwise two result shapes
// exist in the estate — a bool, and an HTTP-style status code — and adapting
// both here means a service does not have to change to become gradeable.
func interpret(name string, raw map[string]interface{}) (checkResult, error) {
	if s, ok := raw["error"].(string); ok && strings.TrimSpace(s) != "" {
		return checkResult{Name: name, Error: s}, nil
	}

	message, _ := raw["message"].(string)

	passed := func(ok bool) (checkResult, error) {
		return checkResult{Name: name, Passed: &ok, Message: message}, nil
	}

	switch v := raw["result"].(type) {
	case bool:
		return passed(v)
	case int:
		return passed(v >= 200 && v < 300)
	case int64:
		return passed(v >= 200 && v < 300)
	case float64: // a result that has been through JSON arrives as float64
		return passed(v >= 200 && v < 300)
	default:
		return checkResult{}, fmt.Errorf(`result is %T, want a bool or a status code`, raw["result"])
	}
}

func writeVerdict(w io.Writer, r checkResult) ([]byte, error) {
	body, err := json.Marshal(verdict{Checks: []checkResult{r}})
	if err != nil {
		return nil, fmt.Errorf("encoding the verdict: %w", err)
	}
	// This write is CHECKED, unlike the diagnostics on stderr. stdout is the
	// channel the verdict travels on — lms-task-service reads the Job's log to
	// learn it — so a failed write here means the result was lost, and reporting
	// success would be the silent-verdict-loss this file was rewritten to fix.
	if _, err := fmt.Fprintln(w, string(body)); err != nil {
		return nil, fmt.Errorf("writing the verdict to stdout: %w", err)
	}
	return body, nil
}

// deliver POSTs the verdict. It runs after the verdict is already on stdout, so
// a delivery failure reports an error without discarding a correct result —
// the original's log.Fatalf threw the answer away.
func deliver(stderr io.Writer, client *http.Client, url string, body []byte) error {
	_, _ = fmt.Fprintln(stderr, "delivering verdict to "+url)
	resp, err := client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("delivering the verdict to %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Any 2xx. The original accepted only 200, so a receiver answering 201 or
	// 202 looked like a failure.
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("callback %s answered %s", url, resp.Status)
	}
	return nil
}
