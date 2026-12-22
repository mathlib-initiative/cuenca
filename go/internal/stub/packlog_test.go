package stub

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

func packManifest(dir string) *pb.Manifest {
	return &pb.Manifest{JobId: "pkg_M:ltar", Toolchain: "/tc", Cmd: "/tc/leantar",
		Inputs: []string{filepath.Join(dir, "M.trace")}, Outputs: []string{filepath.Join(dir, "M.ltar")}}
}

func TestPackHintsOnlyForNativePacksAndNeverFailTheJob(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "cache-packs.jsonl")
	cfg := Config{PackLog: log}
	m := packManifest(dir)
	var warnings bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&warnings, nil))
	// A missing archive only logs a warning.
	cfg.recordPack(logger, m, m.Outputs)
	if _, err := os.Stat(log); !os.IsNotExist(err) || !strings.Contains(warnings.String(), "record native pack hint") {
		t.Fatalf("missing archive wrote a hint or logged nothing: %v %q", err, warnings.String())
	}
	if err := os.WriteFile(m.Outputs[0], []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	// Ordinary compiler jobs, other outputs and a disabled log record nothing.
	compile := &pb.Manifest{JobId: "pkg_M", Toolchain: "/tc", Cmd: "/tc/lean", Inputs: m.Inputs, Outputs: m.Outputs}
	cfg.recordPack(logger, compile, compile.Outputs)
	cfg.recordPack(logger, m, []string{filepath.Join(dir, "other.ltar")})
	Config{}.recordPack(logger, m, m.Outputs)
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Fatalf("a non-pack job wrote a hint: %v", err)
	}
	cfg.recordPack(logger, m, m.Outputs)
	cfg.recordPack(logger, m, m.Outputs)
	data, err := os.ReadFile(log)
	line := "\n{\"h\":\"" + hexHash(t, "archive") + "\",\"n\":7}\n"
	if err != nil || string(data) != line+line {
		t.Fatalf("pack log %q %v", data, err)
	}
}

// A pack hint carries the traces' depHash only when every trace names the
// same well-formed one.
func TestPackHintCarriesTheTraceInputHash(t *testing.T) {
	dir := t.TempDir()
	m := packManifest(dir)
	other := filepath.Join(dir, "M.ilean.trace")
	m.Inputs = append(m.Inputs, other)
	if err := os.WriteFile(m.Outputs[0], []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	base := "{\"h\":\"" + hexHash(t, "archive") + "\",\"n\":7"
	for name, c := range map[string]struct{ first, second, want string }{
		"same":      {`{"depHash":"00000000000000ab","log":[]}`, `{"depHash":"00000000000000ab"}`, base + fmt.Sprintf(`,"d":"00000000000000ab","s":"%x"}`, sha256.Sum256([]byte("archive")))},
		"differ":    {`{"depHash":"00000000000000ab"}`, `{"depHash":"00000000000000cd"}`, base + "}"},
		"malformed": {`{"depHash":"00000000000000AB"}`, `{"depHash":"00000000000000AB"}`, base + "}"},
		"number":    {`{"depHash":171}`, `{"depHash":171}`, base + "}"},
		"missing":   {`{"depHash":"00000000000000ab"}`, "", base + "}"},
		"torn":      {`{"depHash":"00000000000000ab"`, `{"depHash":"00000000000000ab"}`, base + "}"},
	} {
		t.Run(name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "cache-packs.jsonl")
			os.Remove(other)
			if err := os.WriteFile(m.Inputs[0], []byte(c.first), 0600); err != nil {
				t.Fatal(err)
			}
			if c.second != "" {
				if err := os.WriteFile(other, []byte(c.second), 0600); err != nil {
					t.Fatal(err)
				}
			}
			Config{PackLog: log}.recordPack(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)), m, m.Outputs)
			data, err := os.ReadFile(log)
			if err != nil || string(data) != "\n"+c.want+"\n" || len(c.want) > 128 {
				t.Fatalf("pack log %q %v", data, err)
			}
		})
	}
}

func TestPackLogStopsAtItsBound(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "cache-packs.jsonl")
	m := packManifest(dir)
	if err := os.WriteFile(m.Outputs[0], []byte("archive"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(log, packLogLimit-10); err != nil {
		t.Fatal(err)
	}
	if err := appendPack(log, m.Outputs[0]); err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatalf("append past the bound: %v", err)
	}
	if st, _ := os.Stat(log); st.Size() != packLogLimit-10 {
		t.Fatalf("full log grew to %d", st.Size())
	}
}

func hexHash(t *testing.T, s string) string {
	t.Helper()
	h, err := lakeArchiveHash(strings.NewReader(s), int64(len(s)))
	if err != nil {
		t.Fatal(err)
	}
	const digits = "0123456789abcdef"
	out := make([]byte, 16)
	for i := 15; i >= 0; i-- {
		out[i] = digits[h&15]
		h >>= 4
	}
	return string(out)
}
