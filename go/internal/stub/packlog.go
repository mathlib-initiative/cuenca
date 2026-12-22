package stub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"syscall"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// The pack log (LAKE_DIST_PACK_LOG) lists the native archives that this
// build's successful pack jobs wrote on the head, one JSON line each:
//
//	{"h":"<Lake hash, 16 hex>","n":<bytes>}
//	{"h":"<Lake hash, 16 hex>","n":<bytes>,"d":"<input hash, 16 hex>","s":"<pack SHA-256>"}
//
// "d" is the depHash of the pack's .trace inputs when every trace names the
// same one: the input hash of the row that Lake writes for the archive. The
// cache service keeps such rows for a retry of the same request only
// (retrymap); a hint without it is still an upload hint.
//
// It is only a hint for the deployment's publisher, which may upload such an
// archive before the build ends. The publisher accepts a line only when
// Lake's own cache entry artifacts/<h>.ltar exists with n bytes, and it
// publishes maps only through the existing finalization. A missing, torn or
// dropped line therefore costs nothing but an upload in the final pass, so an
// append never fails the job and is never fsynced.
const (
	// packLogLimit stops appends once the log is this large. A full build of
	// the RH project packs more than 140,000 archives; each line has fewer
	// than 160 bytes.
	packLogLimit = 64 << 20
)

// nativePackJob reports whether the manifest is Lake's pinned leantar pack
// of one module archive (see nativePackTraces).
func nativePackJob(m *pb.Manifest) bool {
	return len(nativePackTraces(m)) > 0
}

// recordPack appends the pack hint for a finished, successful pack job.
// Errors are logged and otherwise ignored.
func (cfg Config) recordPack(log *slog.Logger, m *pb.Manifest, outputs []string) {
	if cfg.PackLog == "" || !nativePackJob(m) || len(outputs) != 1 || outputs[0] != m.Outputs[0] {
		return
	}
	if err := appendPack(cfg.PackLog, outputs[0], nativePackTraces(m)...); err != nil {
		log.Warn("record native pack hint", "error", err)
	}
}

// traceLimit bounds the bytes read of one trace for its depHash.
const traceLimit = 8 << 20

var depHashPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

// traceInput is the depHash that every trace names, or "" when a trace is
// missing, unreadable, oversized, without a 16-hex depHash, or another trace
// names another one.
func traceInput(traces []string) string {
	input := ""
	for _, path := range traces {
		f, err := os.Open(path)
		if err != nil {
			return ""
		}
		data, err := io.ReadAll(io.LimitReader(f, traceLimit+1))
		f.Close()
		var trace struct {
			DepHash string `json:"depHash"`
		}
		if err != nil || len(data) > traceLimit || json.Unmarshal(data, &trace) != nil || !depHashPattern.MatchString(trace.DepHash) ||
			input != "" && trace.DepHash != input {
			return ""
		}
		input = trace.DepHash
	}
	return input
}

func appendPack(packLog, archive string, traces ...string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > artifactio.MaxSize {
		return fmt.Errorf("native archive is not a bounded regular file")
	}
	digest := sha256.New()
	hash, err := lakeArchiveHash(io.TeeReader(f, digest), st.Size())
	if err != nil {
		return err
	}
	line := fmt.Sprintf("\n{\"h\":\"%016x\",\"n\":%d}\n", hash, st.Size())
	if input := traceInput(traces); input != "" {
		line = fmt.Sprintf("\n{\"h\":\"%016x\",\"n\":%d,\"d\":\"%s\",\"s\":\"%x\"}\n", hash, st.Size(), input, digest.Sum(nil))
	}
	out, err := os.OpenFile(packLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	// Concurrent pack jobs append to the same log; the lock keeps lines whole.
	if err := syscall.Flock(int(out.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	info, err := out.Stat()
	if err != nil {
		return err
	}
	if info.Size()+int64(len(line)) > packLogLimit {
		return fmt.Errorf("native pack log is full")
	}
	_, err = out.WriteString(line)
	return err
}
