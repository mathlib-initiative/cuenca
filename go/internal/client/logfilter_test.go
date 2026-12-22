package client

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// realFailure is the output of "lake build" of Lean v4.37.0-rc1 for a
// library with a module that does not compile, between two Cuenca log lines.
// Only the paths are shorter.
const realFailure = `cuenca scheduler: lake-default
info: demo: no previous manifest, creating one from scratch
⚠ [3/11] Built Demo.Warn (1.2s)
warning: Demo/Warn.lean:1:8: declaration uses ` + "`sorry`" + `
✔ [5/11] Built Demo.Good (1.2s)
✖ [7/11] Building Demo.Bad (1.2s)
trace: .> LEAN_PATH=/w/.lake/build/lib/lean lean /w/Demo/Bad.lean -o /w/.lake/build/lib/lean/Demo/Bad.olean --json
error: Demo/Bad.lean:1:17: Type mismatch
  "x"
has type
  String
but is expected to have type
  Nat
error: Demo/Bad.lean:3:0: Not a definitional equality: the left-hand side
  1
is not definitionally equal to the right-hand side
  2
Some required targets logged failures:
- Demo.Bad
error: build failed
`

// realWarningFailure is "lake build --wfail Demo.Warn" of the same library:
// a failed job with only warnings has the icon ⚠ and the verb "Replaying".
const realWarningFailure = `✔ [2/4] Built Demo.Good
⚠ [3/4] Replaying Demo.Warn
trace: .> LEAN_PATH=/w/.lake/build/lib/lean lean /w/Demo/Warn.lean -o /w/.lake/build/lib/lean/Demo/Warn.olean --json
warning: Demo/Warn.lean:1:8: declaration uses ` + "`sorry`" + `
Some required targets logged failures:
- Demo.Warn
error: build failed
`

func TestLogErrors(t *testing.T) {
	h := newHarness(t)
	token := h.tokenFile(strings.Repeat("t", 40))
	serve := func(log, state string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/log") {
				w.Header().Set("Cuenca-Log-Attempt", "1")
				w.Header().Set("Cuenca-Log-Start", "0")
				w.Header().Set("Cuenca-Log-Size", strconv.Itoa(len(log)))
				w.Write([]byte(log))
				return
			}
			w.Write([]byte(statusJSON("rh-1", state)))
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	failed := `"state":"failed","failure":"build","settled":true`
	for _, c := range []struct{ log, want string }{
		{realFailure, realFailure[strings.Index(realFailure, "✖ [7/11]"):]},
		{realWarningFailure, realWarningFailure[strings.Index(realWarningFailure, "⚠ [3/4]"):]},
	} {
		h.expect(0, "--url", serve(c.log, failed), "--token-file", token, "log", "rh-1", "--errors")
		if h.stdout.String() != c.want || h.stderr.Len() != 0 {
			t.Errorf("stdout\n%s\nwant\n%s\nstderr %q", h.stdout, c.want, h.stderr)
		}
	}
	// Without a match, a failed build gets the last 50 lines.
	var log strings.Builder
	for i := range 60 {
		log.WriteString("line " + strconv.Itoa(i) + "\n")
	}
	h.expect(0, "--url", serve(log.String(), failed), "--token-file", token, "log", "rh-1", "--errors")
	if h.stdout.String() != log.String()[strings.Index(log.String(), "line 10\n"):] ||
		h.stderr.String() != "cuenca-client: the error filter found no failed job; the last 50 lines of the log follow\n" {
		t.Errorf("fallback: stdout %q, stderr %q", h.stdout, h.stderr)
	}
	h.expect(0, "--url", serve(log.String(), `"state":"succeeded","settled":true`), "--token-file", token, "log", "rh-1", "--errors")
	if h.stdout.Len() != 0 || h.stderr.Len() != 0 {
		t.Errorf("a succeeded build: stdout %q, stderr %q", h.stdout, h.stderr)
	}
}
