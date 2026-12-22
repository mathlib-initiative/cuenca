package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	buildsPath   = "/v1/repo-builds"
	sessionsPath = "/v1/sessions"
	pollInterval = 2 * time.Second
	// heartbeat repeats a state line after this time without output.
	heartbeat = 60 * time.Second
	// pollBudget is the retry budget of one status poll of wait and
	// follow without --retry-seconds: the time of continuous failure that
	// they accept.
	pollBudget = 300 * time.Second
)

var (
	namePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,53}$`)
	commitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
	wordPattern   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,31}$`)
)

func terminal(state any) bool {
	return state == "succeeded" || state == "failed" || state == "cancelled"
}

// word shows only short state names; it never echoes other service text.
func word(value any) string {
	if s, ok := value.(string); ok && wordPattern.MatchString(s) {
		return s
	}
	return "unknown"
}

func clockText(d time.Duration) string {
	seconds := int64(d / time.Second)
	hours, minutes := seconds/3600, seconds/60%60
	if hours > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", hours, minutes, seconds%60)
	}
	return fmt.Sprintf("%dm%02ds", minutes, seconds%60)
}

// progress prints state lines on stderr: a line when the state text
// changes, and again after 60 seconds without output.
type progress struct {
	c      *cli
	quiet  bool
	start  time.Time
	shown  string
	output time.Time
}

func (c *cli) progress(quiet bool) *progress {
	now := c.env.now()
	return &progress{c: c, quiet: quiet, start: now, output: now}
}

func (p *progress) line(text string) {
	now := p.c.env.now()
	if p.quiet || (text == p.shown && now.Sub(p.output) < heartbeat) {
		return
	}
	fmt.Fprintf(p.c.env.stderr, "[%s] %s\n", clockText(now.Sub(p.start)), text)
	p.shown, p.output = text, now
}

// wrote records output that is not a state line, such as log bytes.
func (p *progress) wrote() { p.output = p.c.env.now() }

// printed is a writer that records each write as output of p. A filter
// before it can drop bytes; only the bytes that reach it count.
type printed struct {
	w io.Writer
	p *progress
}

func (o printed) Write(b []byte) (int, error) {
	if len(b) > 0 {
		o.p.wrote()
	}
	return o.w.Write(b)
}

// poll reads the status of id once, with the retry budget of a poll. The
// budget ends at the deadline of the command.
func (c *cli) poll(ctx context.Context, a *api, id string, deadline time.Time) ([]byte, map[string]any, error) {
	budget := min(c.pollBudget, max(deadline.Sub(c.env.now()), 0))
	raw, err := a.within(budget).call(ctx, "GET", buildsPath+"/"+id, nil)
	if err != nil {
		return nil, nil, err
	}
	result, err := statusResult(raw, id)
	if err != nil {
		return nil, nil, err
	}
	c.status = raw
	return raw, result, nil
}

// waitDeadline is the end of a wait or follow command that starts at start:
// timeout seconds later, or no end when timeout is 0.
func waitDeadline(start time.Time, timeout int) time.Time {
	if timeout == 0 {
		// About 100 years: the build and its publication end long before.
		return start.Add(100 * 365 * 24 * time.Hour)
	}
	return start.Add(time.Duration(timeout) * time.Second)
}

// timedOut is the error of a client timeout.
func (c *cli) timedOut(id string) error {
	return failNext(exitTimeout, "the client timeout passed; the build "+id+" continues", command(c.origin, "follow", id))
}

// pollFailure is the error of a poll that failed: a timeout when the
// deadline passed, else the error with the next steps.
func (c *cli) pollFailure(err error, id string, deadline time.Time) error {
	switch exitCode(err) {
	case exitUnavailable:
		if !c.env.now().Before(deadline) {
			return c.timedOut(id)
		}
		return note(err, "; the build "+id+" continues", command(c.origin, "follow", id))
	case exitLogin:
		return note(err, "; the build "+id+" continues", command(c.origin, "auth", "login"), command(c.origin, "follow", id))
	}
	return err
}

// settled prints the last line and the next step of a settled build.
func (c *cli) settled(p *progress, id string, result map[string]any, code int) {
	if !p.quiet {
		fmt.Fprintf(c.env.stderr, "[%s] %s\n", clockText(c.env.now().Sub(p.start)), finalText(id, result, code))
	}
	switch {
	case code == exitBuildFailed:
		fmt.Fprintln(c.env.stderr, "cuenca-client: next: "+command(c.origin, "log", id, "--errors"))
	case code == exitNoAnswer && result["retryable"] == true:
		fmt.Fprintln(c.env.stderr, "cuenca-client: next: submit again with a new request ID")
	}
}

// wait polls every 2 seconds until the build settles. It prints the status
// on stdout and returns the exit code of the build.
func (c *cli) wait(ctx context.Context, a *api, o *options) (int, error) {
	id := o.requestID
	p := c.progress(o.quiet)
	deadline := waitDeadline(p.start, o.timeout)
	for {
		raw, result, err := c.poll(ctx, a, id, deadline)
		if err != nil {
			err = c.pollFailure(err, id, deadline)
			return exitCode(err), err
		}
		if code, done := buildExit(result); done {
			c.settled(p, id, result, code)
			return code, printRaw(c.env.stdout, raw)
		}
		p.line(stateText(result))
		if !c.env.now().Add(pollInterval).Before(deadline) {
			err := c.timedOut(id)
			return exitCode(err), err
		}
		if err := c.env.sleep(ctx, pollInterval); err != nil {
			return exitInterrupted, err
		}
	}
}

// openLog reads one bounded range from the live or retained log. The caller
// closes the response body after consuming the range and checks its bounds
// after handling attempt changes: a past-the-end request has start > size.
func openLog(ctx context.Context, a *api, path string, from int64) (*http.Response, int, int64, int64, error) {
	resp, err := a.open(ctx, "GET", path+"?from="+strconv.FormatInt(from, 10), nil, maxLog)
	if err != nil {
		return nil, 0, 0, 0, err
	}
	attempt, errA := strconv.Atoi(resp.Header.Get("Cuenca-Log-Attempt"))
	size, errS := strconv.ParseInt(resp.Header.Get("Cuenca-Log-Size"), 10, 64)
	start, errF := strconv.ParseInt(resp.Header.Get("Cuenca-Log-Start"), 10, 64)
	if errA != nil || errS != nil || errF != nil || attempt < 0 || size < 0 || start < 0 {
		resp.Body.Close()
		return nil, 0, 0, 0, invalidReply("controller log reply lacks its position")
	}
	return resp, attempt, start, size, nil
}

// follow writes the build log to stdout as it grows, from the preparation
// diagnostic to the log of the last attempt, until the build settles. It
// returns the exit code of the build, as wait.
func (c *cli) follow(ctx context.Context, a *api, o *options) (int, error) {
	id := o.requestID
	p := c.progress(o.quiet)
	deadline := waitDeadline(p.start, o.timeout)
	out := io.Writer(printed{c.env.logOutput(), p})
	var filter *logFilter
	if o.errors {
		filter = newLogFilter(out)
		out = filter
	}
	// offset is the stream position that the client has printed, and size
	// the length of the stream at the last read.
	attempt, offset, size := -1, int64(0), int64(0)
	// readLog prints one range of the log from offset. It returns false when
	// the log started anew and must be read again from its beginning.
	// lastRead is the passing failure of the last read, or nil.
	var lastRead error
	readLog := func() (bool, error) {
		limit, cancel := context.WithTimeout(ctx, jsonTimeout)
		defer cancel()
		resp, n, first, total, err := openLog(limit, a, buildsPath+"/"+id+"/log", offset)
		lastRead = nil
		if transient(err) {
			lastRead = err
			return true, nil // A passing failure: the next poll asks again.
		}
		if httpStatus(err) == http.StatusNotFound {
			return true, nil // No log yet.
		}
		if err != nil {
			return true, err
		}
		defer resp.Body.Close()
		if n < attempt {
			// The newest attempt has no log yet; this log is of an older one.
			return true, nil
		}
		if n != attempt || total < offset {
			if attempt >= 0 {
				p.line(fmt.Sprintf("log of attempt %d", n))
			}
			anew := attempt < 0 && offset == 0
			attempt, offset = n, 0
			if !anew {
				return false, nil
			}
		}
		if first < offset || first > total {
			return true, invalidReply("controller log reply lacks its position")
		}
		if first > offset {
			// The machine's log rotated past bytes that were not read.
			if _, err := fmt.Fprintf(out, "\n[cuenca: %d bytes of the log were overwritten before they were read.]\n", first-offset); err != nil {
				return true, fail("cannot write output")
			}
		}
		written, err := copyBounded(out, resp.Body, maxLog)
		offset, size = max(offset, first)+written, total
		if err == errWrite {
			return true, fail("cannot write output")
		}
		return true, nil
	}
	for {
		_, result, err := c.poll(ctx, a, id, deadline)
		if err != nil {
			err = c.pollFailure(err, id, deadline)
			return exitCode(err), err
		}
		code, done := buildExit(result)
		// After a settled status the log is final: one more read takes its
		// end, and a passing failure of that read is tried again.
		for tries := 0; ; {
			before := offset
			again, err := readLog()
			if err != nil {
				return exitCode(err), err
			}
			if !again || (offset > before && offset < size) {
				// A new attempt, or more of the log than one range.
				continue
			}
			if !done || offset > before || tries >= 4 || lastRead == nil {
				break
			}
			tries++
			if err := c.env.sleep(ctx, pollInterval); err != nil {
				return exitInterrupted, err
			}
		}
		if done {
			if filter != nil {
				if err := filter.Close(); err != nil {
					return exitRefused, fail("cannot write output")
				}
				if code != exitOK {
					if err := c.fallback(filter); err != nil {
						return exitCode(err), err
					}
				}
			}
			c.settled(p, id, result, code)
			return code, nil
		}
		p.line(stateText(result))
		if !c.env.now().Add(pollInterval).Before(deadline) {
			err := c.timedOut(id)
			return exitCode(err), err
		}
		if err := c.env.sleep(ctx, pollInterval); err != nil {
			return exitInterrupted, err
		}
	}
}

// fallback prints the last 50 lines of the log when the error filter found
// nothing.
func (c *cli) fallback(filter *logFilter) error {
	if filter.matched {
		return nil
	}
	fmt.Fprintf(c.env.stderr, "cuenca-client: the error filter found no failed job; the last %d lines of the log follow\n", fallbackSize)
	_, err := filter.fallback()
	return err
}

// log prints the build log, its last lines (--tail) or its errors (--errors).
func (c *cli) log(ctx context.Context, a *api, o *options) (int, error) {
	path := buildsPath + "/" + o.requestID + "/log"
	if o.tail > 0 {
		return c.tail(ctx, a, path, o.tail)
	}
	out := c.env.logOutput()
	var filter *logFilter
	if o.errors {
		filter = newLogFilter(out)
		out = filter
	}
	if err := printLog(ctx, a, path, out); err != nil {
		return exitCode(err), err
	}
	if filter == nil {
		return exitOK, nil
	}
	if err := filter.Close(); err != nil {
		return exitRefused, fail("cannot write output")
	}
	if filter.matched {
		return exitOK, nil
	}
	// Only a failed build needs the fallback.
	raw, err := a.call(ctx, "GET", buildsPath+"/"+o.requestID, nil)
	if err != nil {
		return exitCode(err), err
	}
	result, err := statusResult(raw, o.requestID)
	if err != nil {
		return exitCode(err), err
	}
	if code, _ := buildExit(result); code == exitOK || !terminal(result["state"]) {
		return exitOK, nil
	}
	if err := c.fallback(filter); err != nil {
		return exitCode(err), err
	}
	return exitOK, nil
}

// printLog stops at the size from its first response, even if the build keeps
// writing. A rotated range retains the same gap marker as follow.
func printLog(ctx context.Context, a *api, path string, out io.Writer) error {
	offset, end := int64(0), int64(-1)
	attempt := -1
	for end < 0 || offset < end {
		limit, cancel := context.WithTimeout(ctx, jsonTimeout)
		var resp *http.Response
		var start, size int64
		var current int
		err := a.retrying(limit, func(ctx context.Context) error {
			var err error
			resp, current, start, size, err = openLog(ctx, a, path, offset)
			return err
		})
		if err != nil {
			cancel()
			return err
		}
		if end < 0 {
			end, attempt = size, current
		} else if current != attempt {
			resp.Body.Close()
			cancel()
			break
		}
		if start > size {
			resp.Body.Close()
			cancel()
			return invalidReply("controller log reply lacks its position")
		}
		if start < offset {
			resp.Body.Close()
			cancel()
			return invalidReply("controller log range moved backwards")
		}
		if start > offset {
			if _, err := fmt.Fprintf(out, "\n[cuenca: %d bytes of the log were overwritten before they were read.]\n", start-offset); err != nil {
				resp.Body.Close()
				cancel()
				return fail("cannot write output")
			}
		}
		written, err := copyBounded(out, io.LimitReader(resp.Body, max(end-start, 0)), maxLog)
		resp.Body.Close()
		cancel()
		if err == errWrite {
			return fail("cannot write output")
		}
		if err != nil {
			return unavailable()
		}
		offset = start + written
		if written == 0 && offset < end {
			return invalidReply("controller log range made no progress")
		}
	}
	return nil
}

// tailWindow is the end of the log that --tail reads.
const tailWindow = 1 << 20

// tail prints the last n lines of the log. It reads at most the last 1 MiB
// with the range route: one range from the start, and when that range does
// not reach the end, ranges from 1 MiB before that end until they reach it.
func (c *cli) tail(ctx context.Context, a *api, path string, n int) (int, error) {
	attempt := -1
	// read returns one range from the position from: its bytes, the
	// position of its first byte and the size of the log.
	read := func(from int64) ([]byte, int64, int64, error) {
		var data []byte
		var start, size int64
		err := a.retrying(ctx, func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, jsonTimeout)
			defer cancel()
			resp, current, first, total, err := openLog(ctx, a, path, from)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			start, size = first, total
			if attempt < 0 {
				attempt = current
			} else if current != attempt {
				data = nil
				return nil
			}
			if start < from || start > size {
				return invalidReply("controller log reply lacks its position")
			}
			if data, err = io.ReadAll(io.LimitReader(resp.Body, min(maxLog, size-start))); err != nil {
				return unavailable()
			}
			return nil
		})
		return data, start, size, err
	}
	data, start, size, err := read(0)
	if err == nil && start+int64(len(data)) < size {
		// The first range does not reach the end of the log: read from 1 MiB
		// before that end. A range can end before the end of the log, so
		// read ranges until they reach it.
		end, pos := size, max(size-tailWindow, 0)
		data = nil
		for pos < end {
			var part []byte
			var at int64
			if part, at, _, err = read(pos); err != nil || len(part) == 0 {
				break
			}
			if data == nil {
				start, data = at, []byte{}
			}
			part = part[:min(int64(len(part)), max(end-at, 0))]
			data, pos = append(data, part...), at+int64(len(part))
			if len(part) == 0 {
				break
			}
		}
	}
	if err == nil && start > 0 {
		// Data that does not start at the beginning of the log starts in a
		// line: drop that partial line.
		if i := indexNewline(data); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	if err != nil {
		return exitCode(err), err
	}
	lines := splitLines(data)
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	out := c.env.logOutput()
	for _, line := range lines {
		if _, err := out.Write(line); err != nil {
			return exitRefused, fail("cannot write output")
		}
	}
	return exitOK, nil
}

func indexNewline(b []byte) int {
	for i, ch := range b {
		if ch == '\n' {
			return i
		}
	}
	return -1
}

// splitLines splits after each newline; a last line without one stays.
func splitLines(b []byte) [][]byte {
	var lines [][]byte
	for len(b) > 0 {
		i := indexNewline(b)
		if i < 0 {
			lines = append(lines, b)
			break
		}
		lines, b = append(lines, b[:i+1]), b[i+1:]
	}
	return lines
}

func digestOf(n int64, sum []byte) object {
	return object{{"bytes", n}, {"sha256", hex.EncodeToString(sum[:])}}
}

// collect saves a terminal result and its diagnostics, including failed
// builds. collection.json is written last; its absence means collection is
// incomplete. Files are data only: nothing is extracted or executed. The
// code is the code of the build. When collect fails after it created the
// output directory, it removes that directory, so that the same command
// can run again.
func (c *cli) collect(ctx context.Context, a *api, id, output string, withCache bool) (receipt object, code int, err error) {
	raw, err := a.call(ctx, "GET", buildsPath+"/"+id, nil)
	if err != nil {
		return nil, exitCode(err), err
	}
	result, err := statusResult(raw, id)
	if err != nil {
		return nil, exitCode(err), err
	}
	status, err := decodeObject(raw, "invalid controller response")
	if err != nil {
		return nil, exitCode(err), err
	}
	controller := objectAt(status, "controller")
	state := result["state"]
	if !terminal(state) {
		err := failNext(exitRefused, "the build has not ended", command(c.origin, "wait", id))
		return nil, exitCode(err), err
	}
	code, _ = buildExit(result)
	// A new directory avoids merging files from different requests or retries.
	if err := os.Mkdir(output, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil, exitRefused, fail("the output directory " + output + " already exists")
		}
		return nil, exitRefused, fail("cannot create the output directory")
	}
	defer func() {
		if err != nil {
			os.RemoveAll(output)
		}
	}()
	if err := writeNew(filepath.Join(output, "result.json"), raw); err != nil {
		return nil, exitRefused, err
	}
	sum := sha256.Sum256(raw)
	files := object{{"result.json", digestOf(int64(len(raw)), sum[:])}}
	logState := "available"
	var logFile *os.File
	hash := sha256.New()
	n, err := a.fetch(ctx, "GET", buildsPath+"/"+id+"/log", nil, maxLog, func() (io.Writer, error) {
		f, err := createNew(filepath.Join(output, "build.log"))
		logFile = f
		return io.MultiWriter(f, hash), err
	})
	if logFile != nil {
		if err == nil {
			err = syncClose(logFile)
		} else {
			logFile.Close()
		}
	}
	switch {
	case httpStatus(err) == 404:
		// Early cancellation or capture failure can have no build log.
		logState = "unavailable"
	case err != nil:
		return nil, exitCode(err), err
	default:
		files = append(files, field{"build.log", digestOf(n, hash.Sum(nil))})
	}
	var cacheState any = "unavailable"
	if cache, ok := controller["cache"].(map[string]any); ok {
		if value, ok := cache["state"]; ok {
			cacheState = value
		}
	}
	receipt = object{{"version", 1}, {"request_id", id}, {"state", state}, {"log", logState},
		{"files", files}, {"cache_state", cacheState}}
	if withCache && cacheState == "published" {
		digest, _ := objectAt(objectAt(controller, "cache"), "ack")["accepted_map_sha256"].(string)
		if len(digest) != 64 {
			return nil, exitUnavailable, invalidReply("published cache has no accepted mapping identity")
		}
		cache, err := c.downloadCache(ctx, a, buildsPath+"/"+id+"/cache", filepath.Join(output, "cache"), digest, id)
		if err != nil {
			return nil, exitCode(err), err
		}
		receipt = append(receipt, field{"cache", cache})
	}
	if err := writeCanonical(filepath.Join(output, "collection.json"), receipt); err != nil {
		return nil, exitCode(err), err
	}
	return receipt, code, nil
}

// sessionCommand runs session open, status, list or close. It prints the
// session JSON on stdout and one line for a person on stderr.
func (c *cli) sessionCommand(ctx context.Context, a *api, o *options) (int, error) {
	var status int
	var raw []byte
	var err error
	switch o.positionals[0] {
	case "open":
		status, raw, err = a.callStatus(ctx, "POST", sessionsPath, map[string]any{"session_id": o.requestID, "project": o.project})
	case "status":
		raw, err = a.call(ctx, "GET", sessionsPath+"/"+o.requestID, nil)
	case "close":
		raw, err = a.call(ctx, "DELETE", sessionsPath+"/"+o.requestID, nil)
	case "list":
		raw, err = a.call(ctx, "GET", sessionsPath, nil)
	}
	if err != nil {
		return exitCode(err), err
	}
	reply, err := decodeObject(raw, "invalid controller response")
	if err != nil {
		return exitCode(err), err
	}
	if err := printRaw(c.env.stdout, raw); err != nil {
		return exitCode(err), err
	}
	now := c.env.now()
	switch o.positionals[0] {
	case "open":
		state := "is already open"
		if status == http.StatusCreated {
			state = "opened"
		}
		fmt.Fprintln(c.env.stderr, sessionLine(reply, now, state))
	case "close":
		line := sessionLine(reply, now, "")
		if request := text(reply["request"]); request != "" && namePattern.MatchString(request) &&
			reply["request_state"] != nil && !terminal(reply["request_state"]) {
			line += "; it cancels the build " + request + " that runs"
		}
		fmt.Fprintln(c.env.stderr, line)
	case "status":
		fmt.Fprintln(c.env.stderr, sessionLine(reply, now, ""))
	case "list":
		sessions, _ := reply["sessions"].([]any)
		if len(sessions) == 0 {
			fmt.Fprintln(c.env.stderr, "no sessions")
		}
		for _, item := range sessions {
			if v, ok := item.(map[string]any); ok {
				fmt.Fprintln(c.env.stderr, sessionLine(v, now, ""))
			}
		}
	}
	return exitOK, nil
}

// sessionLine describes a session for a person: "session my-fix (tauceti):
// open; idle limit in 24m; lifetime limit in 7h10m; 3 builds; last build
// patch-... succeeded". state replaces the state of the reply when it is
// not empty.
func sessionLine(v map[string]any, now time.Time, state string) string {
	id, project := word(v["session_id"]), word(v["project"])
	if s, ok := v["session_id"].(string); ok && namePattern.MatchString(s) {
		id = s
	}
	if state == "" {
		state = word(v["state"])
		if reason, ok := v["reason"].(string); ok && wordPattern.MatchString(reason) {
			state += " (" + reason + ")"
		}
	}
	parts := []string{fmt.Sprintf("session %s (%s): %s", id, project, state)}
	if v["state"] == "open" {
		if at, ok := timeOf(v["idle_expires_at"]); ok {
			parts = append(parts, "idle limit in "+spanText(at.Sub(now)))
		} else if v["request_state"] != nil && !terminal(v["request_state"]) {
			parts = append(parts, "idle limit 30m after the build ends")
		}
		if at, ok := timeOf(v["expires_at"]); ok {
			parts = append(parts, "lifetime limit in "+spanText(at.Sub(now)))
		}
	}
	if n, ok := integer(v["builds"]); ok {
		parts = append(parts, fmt.Sprintf("%d builds", n))
	}
	if request, ok := v["request"].(string); ok && namePattern.MatchString(request) {
		parts = append(parts, "last build "+request+" "+word(v["request_state"]))
	}
	return strings.Join(parts, "; ")
}

func timeOf(value any) (time.Time, bool) {
	s, ok := value.(string)
	if !ok {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil
}
