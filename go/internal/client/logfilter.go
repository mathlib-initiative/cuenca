package client

import (
	"bytes"
	"io"
	"regexp"
	"strings"
)

// The --errors filter reads Lake's build output. Lake (src/lake,
// Lake/Build/Run.lean, reportJob) prints one line for each job that has
// output: "ICON [N/M] VERB CAPTION", with " (Optional)" after the bracket
// for an optional job. The job's log follows on the next lines. ICON is the
// highest log level (ℹ, ⚠ or ✖), ✔ for a job without output and ⊘ for a
// cancelled job. VERB is "Building", "Running", ... when the job failed and
// "Built", "Ran", ... when it did not (JobAction.verb). With
// --warnings-as-errors a failed job has the icon ⚠, so the verb decides.
// After the jobs, Lake prints "Some required targets logged failures:", the
// failed captions and "error: build failed".
var (
	jobLine    = regexp.MustCompile(`^[ℹ⚠✖✔⊘] \[\d+/\d+\]( \(Optional\))? (\S+)`)
	ansiEscape = regexp.MustCompile("\x1b\\[[0-9;?]*[A-Za-z]")
	failedVerb = map[string]bool{"Building": true, "Running": true, "Replaying": true, "Fetching": true,
		"Unpacking": true, "Reusing": true}
)

const (
	failureList  = "Some required targets logged failures:"
	fallbackSize = 50
)

// logFilter passes only the blocks of failed jobs, each "error: " line
// outside a job block, and all lines from the failure list to the end. It
// keeps the last 50 lines of the log for the fallback.
type logFilter struct {
	w       io.Writer
	partial []byte
	inBlock bool
	inList  bool
	matched bool
	last    [][]byte
}

func newLogFilter(w io.Writer) *logFilter { return &logFilter{w: w} }

func (f *logFilter) Write(p []byte) (int, error) {
	data := append(f.partial, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		if err := f.line(data[:i+1]); err != nil {
			return 0, err
		}
		data = data[i+1:]
	}
	f.partial = append([]byte(nil), data...)
	return len(p), nil
}

// Close passes a last line without a newline.
func (f *logFilter) Close() error {
	if len(f.partial) == 0 {
		return nil
	}
	line := append(f.partial, '\n')
	f.partial = nil
	return f.line(line)
}

func (f *logFilter) line(line []byte) error {
	if len(f.last) == fallbackSize {
		f.last = f.last[1:]
	}
	f.last = append(f.last, append([]byte(nil), line...))
	clean := strings.TrimLeft(ansiEscape.ReplaceAllString(string(line), ""), "\r")
	pass := false
	switch match := jobLine.FindStringSubmatch(clean); {
	case strings.HasPrefix(clean, failureList):
		f.inList = true
	case match != nil:
		f.inBlock = strings.HasPrefix(clean, "✖") || failedVerb[match[2]]
		pass = f.inBlock
	default:
		pass = f.inBlock || strings.HasPrefix(clean, "error: ")
	}
	if !pass && !f.inList {
		return nil
	}
	f.matched = true
	if _, err := f.w.Write(line); err != nil {
		return errWrite
	}
	return nil
}

// fallback writes the last 50 lines of the log when the filter passed
// nothing. It reports whether it wrote them.
func (f *logFilter) fallback() (bool, error) {
	if f.matched {
		return false, nil
	}
	for _, line := range f.last {
		if _, err := f.w.Write(line); err != nil {
			return true, fail("cannot write output")
		}
	}
	return true, nil
}
