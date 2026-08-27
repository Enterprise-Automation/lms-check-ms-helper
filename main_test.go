package checks

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// env builds a getenv func from a map, so tests never touch the real
// environment and can run in parallel.
func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// decode parses what the helper wrote to stdout. Every test asserts on this
// rather than on a substring, because the contract is the JSON document, not
// the text around it.
func decode(t *testing.T, out string) verdict {
	t.Helper()
	var v verdict
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("stdout is not the verdict contract: %v\nstdout was: %q", err, out)
	}
	return v
}

func passing() map[string]interface{} { return map[string]interface{}{"result": true} }

// The whole point of the change: a parser reading stdout must get the verdict
// and nothing else. Narration belongs on stderr.
func TestStdoutCarriesOnlyTheVerdict(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), http.DefaultClient); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}

	v := decode(t, out.String())
	if len(v.Checks) != 1 || v.Checks[0].Name != "disks" || v.Checks[0].Passed == nil || !*v.Checks[0].Passed {
		t.Errorf("verdict = %+v, want one passing check named disks", v.Checks)
	}
	if errOut.Len() == 0 {
		t.Error("stderr is empty; the narration should have gone there")
	}
}

func TestFalseResultIsAFailedCheck(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "repo_exists", function: func() map[string]interface{} {
		return map[string]interface{}{"result": false, "message": "create the repo first"}
	}}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "repo_exists"}), http.DefaultClient); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}

	v := decode(t, out.String())
	if v.Checks[0].Passed == nil || *v.Checks[0].Passed {
		t.Error("passed is not false")
	}
	if v.Checks[0].Message != "create the repo first" {
		t.Errorf("message = %q, want the handler's student-facing message", v.Checks[0].Message)
	}
	if v.Checks[0].Error != "" {
		t.Errorf("error = %q, want empty: this is a genuine failure, not an unevaluatable check", v.Checks[0].Error)
	}
}

// A handler's "error" means the check could not be EVALUATED — a missing
// token, a rate limit, an unreachable host. lms-task-service addresses that to
// the MENTOR and refuses to render it as a student failure. Mapping it onto
// "message" would tell a student "github returned 403", which is the exact
// inversion check.Check's own comment warns about.
func TestHandlerErrorBecomesAnErroredCheckNotAFailure(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "repo_exists", function: func() map[string]interface{} {
		return map[string]interface{}{"result": false, "error": "CHECK_TOKEN is not set"}
	}}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "repo_exists"}), http.DefaultClient); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}

	v := decode(t, out.String())
	if v.Checks[0].Error != "CHECK_TOKEN is not set" {
		t.Errorf("error = %q, want the handler's error text", v.Checks[0].Error)
	}
	if v.Checks[0].Message != "" {
		t.Errorf("message = %q, want empty: an unevaluatable check has nothing to tell the student", v.Checks[0].Message)
	}
}

// EvaluateCheckOutput reads "error" BEFORE "passed" precisely because a check
// that could not be evaluated carries no verdict. Emitting passed alongside
// error would claim a verdict that does not exist.
func TestAnErroredCheckCarriesNoPassedField(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: func() map[string]interface{} {
		return map[string]interface{}{"result": 502, "error": "host unreachable"}
	}}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), http.DefaultClient); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}

	var probe struct {
		Checks []map[string]json.RawMessage `json:"checks"`
	}
	if err := json.Unmarshal(out.Bytes(), &probe); err != nil {
		t.Fatalf("stdout did not parse: %v", err)
	}
	if _, present := probe.Checks[0]["passed"]; present {
		t.Errorf("an errored check emitted a passed field: %s", out.String())
	}
}

// lms-check-vmware-ms reports an HTTP-style status rather than a bool. The
// helper adapts both so a service does not have to change to be gradeable.
func TestNumericResultIsReadAsAStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result interface{}
		want   bool
	}{
		{"200 passes", 200, true},
		{"201 passes", 201, true},
		{"404 fails", 404, false},
		{"502 fails", 502, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			reg := []check{{name: "disks", function: func() map[string]interface{} {
				return map[string]interface{}{"result": tc.result}
			}}}

			if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), http.DefaultClient); err != nil {
				t.Fatalf("run() = %v, want nil", err)
			}
			if got := decode(t, out.String()).Checks[0].Passed; got == nil || *got != tc.want {
				t.Errorf("passed = %v, want %v", got, tc.want)
			}
		})
	}
}

// The worst defect in the original: a typo in CHECK_ACTION matched nothing,
// POSTed nothing, and exited 0 — indistinguishable from a check that ran and
// passed.
func TestUnmatchedActionIsAnErrorNotASilentPass(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}

	err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "Get_VM"}), http.DefaultClient)
	if err == nil {
		t.Fatal("run() with an unknown action returned nil; that is the silent-pass bug")
	}
	if !strings.Contains(err.Error(), "Get_VM") {
		t.Errorf("error = %q, want it to name the unmatched action", err)
	}
	// Deliberately NO verdict: a misconfigured action is an error state, not a
	// failed check. Fabricating "passed: false" here would be recorded as the
	// student failing a check called Get_VM. An empty stdout makes
	// EvaluateCheckOutput report status "error", which is the truth.
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty so the grader reports an error rather than a failed check", out.String())
	}
}

func TestEmptyActionIsAnError(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}

	if err := run(&out, &errOut, reg, env(map[string]string{}), http.DefaultClient); err == nil {
		t.Fatal("run() with no CHECK_ACTION returned nil, want an error")
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}
}

// Without a callback configured the check must still work — that is what makes
// it runnable locally and under Jobs-and-logs.
func TestNoCallbackURLSkipsThePostAndSucceeds(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}
	// A client that fails any request it is given, proving none was made.
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("no request should have been made")
	})}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), client); err != nil {
		t.Fatalf("run() = %v, want nil when no callback is configured", err)
	}
	if p := decode(t, out.String()).Checks[0].Passed; p == nil || !*p {
		t.Error("verdict missing or not passing")
	}
}

func TestCallbackReceivesTheVerdict(t *testing.T) {
	var got []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(b)
		got = b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}
	if err := run(&out, &errOut, reg, env(map[string]string{
		"CHECK_ACTION": "disks", "CHECK_CALLBACK_URL": srv.URL,
	}), srv.Client()); err != nil {
		t.Fatalf("run() = %v, want nil", err)
	}
	if !strings.Contains(string(got), `"checks"`) {
		t.Errorf("callback body = %q, want the verdict contract", got)
	}
}

// A correct verdict that cannot be delivered must not be thrown away.
func TestCallbackFailureStillLeavesTheVerdictOnStdout(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}

	err := run(&out, &errOut, reg, env(map[string]string{
		"CHECK_ACTION": "disks", "CHECK_CALLBACK_URL": "http://127.0.0.1:1/call",
	}), client)
	if err == nil {
		t.Fatal("run() = nil, want an error when delivery fails")
	}
	if p := decode(t, out.String()).Checks[0].Passed; p == nil || !*p {
		t.Error("the verdict was lost; it must reach stdout even when the POST fails")
	}
}

// The original accepted only 200, so a receiver answering 201 looked like a
// failure.
func TestAny2xxCallbackIsAccepted(t *testing.T) {
	for _, code := range []int{200, 201, 202, 204} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		var out, errOut bytes.Buffer
		reg := []check{{name: "disks", function: passing}}
		err := run(&out, &errOut, reg, env(map[string]string{
			"CHECK_ACTION": "disks", "CHECK_CALLBACK_URL": srv.URL,
		}), srv.Client())
		srv.Close()
		if err != nil {
			t.Errorf("status %d: run() = %v, want nil", code, err)
		}
	}
}

func TestNon2xxCallbackIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: passing}}
	if err := run(&out, &errOut, reg, env(map[string]string{
		"CHECK_ACTION": "disks", "CHECK_CALLBACK_URL": srv.URL,
	}), srv.Client()); err == nil {
		t.Fatal("run() = nil for a 500 callback, want an error")
	}
}

// json.Marshal's error was discarded, so an unmarshalable result POSTed empty
// bytes silently.
func TestUnmarshalableResultIsAnError(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: func() map[string]interface{} {
		return map[string]interface{}{"result": true, "bad": make(chan int)}
	}}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), http.DefaultClient); err == nil {
		t.Fatal("run() = nil for an unmarshalable result, want an error")
	}
}

func TestMissingResultKeyIsAnError(t *testing.T) {
	var out, errOut bytes.Buffer
	reg := []check{{name: "disks", function: func() map[string]interface{} {
		return map[string]interface{}{"VmId": "2"}
	}}}

	if err := run(&out, &errOut, reg, env(map[string]string{"CHECK_ACTION": "disks"}), http.DefaultClient); err == nil {
		t.Fatal("run() = nil for a result with no verdict, want an error")
	}
}

// A hung callback must not hang the check forever; the original used
// http.DefaultClient, which has no timeout.
func TestDefaultClientHasATimeout(t *testing.T) {
	if defaultClient().Timeout == 0 {
		t.Error("defaultClient() has no timeout; a hung callback would hang the check indefinitely")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// failingWriter fails every write, standing in for a closed or full stdout.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("stdout is gone") }

// A verdict that could not be written has been LOST. Reporting success would be
// exactly the silent loss this file was rewritten to prevent — errcheck found
// this write unchecked, which is how the test came to exist.
func TestWriteVerdictReportsAFailedWrite(t *testing.T) {
	body, err := writeVerdict(failingWriter{}, checkResult{Name: "x", Error: "boom"})
	if err == nil {
		t.Fatal("writeVerdict() = nil error on a failing writer; a lost verdict must never read as success")
	}
	if body != nil {
		t.Errorf("writeVerdict() body = %q, want nil when the write failed", body)
	}
	if !strings.Contains(err.Error(), "writing the verdict") {
		t.Errorf("error = %q, want it to name what failed", err)
	}
}
