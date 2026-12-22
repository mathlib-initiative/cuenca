package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func outboxWorker(t *testing.T) (*Server, *bytes.Buffer) {
	t.Helper()
	base := t.TempDir()
	workspace, toolchain := filepath.Join(base, "workspace"), filepath.Join(base, "toolchain", "bin")
	for _, dir := range []string{filepath.Join(workspace, ".lake"), toolchain} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\ncase \"$2\" in\nfail) printf partial > \"$1\"; exit 42 ;;\nmissing) exit 0 ;;\nsymlink) ln -s \"$3\" \"$1\" ;;\n*) printf native-archive > \"$1\" ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(toolchain, "leantar"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s, err := New(Config{Workspace: workspace, LakeDir: filepath.Join(workspace, ".lake"), Toolchain: toolchain, ToolchainRoot: filepath.Dir(toolchain), AttemptID: "outbox-test", CacheOutboxDir: filepath.Join(base, "outbox"), Slots: 1}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, &logs
}
func packManifest(s *Server, mode string) *pb.Manifest {
	output := filepath.Join(s.cfg.LakeDir, "Main.ltar")
	return &pb.Manifest{AttemptId: s.cfg.AttemptID, JobId: "package_Main:ltar", Cmd: filepath.Join(s.cfg.Toolchain, "leantar"), Args: []string{output, mode}, Outputs: []string{output}}
}
func outboxFiles(t *testing.T, dir, pattern string) []string {
	t.Helper()
	p, e := filepath.Glob(filepath.Join(dir, pattern))
	if e != nil {
		t.Fatal(e)
	}
	return p
}
func TestNativePackPreservesOutboxWithoutClaimingPublication(t *testing.T) {
	s, logs := outboxWorker(t)
	m := packManifest(s, "ok")
	for range 2 {
		r, e := s.Run(t.Context(), &pb.RunReq{Manifest: m})
		if e != nil || r.ExitCode != 0 || r.ExecutorError != "" || len(r.Outputs) != 1 {
			t.Fatalf("pack: %v %v", r, e)
		}
	}
	objects, receipts := outboxFiles(t, s.cfg.CacheOutboxDir, "*.ltar"), outboxFiles(t, s.cfg.CacheOutboxDir, "*.json")
	if len(objects) != 1 || len(receipts) != 1 {
		t.Fatalf("not idempotent: %v %v", objects, receipts)
	}
	data, e := os.ReadFile(receipts[0])
	if e != nil {
		t.Fatal(e)
	}
	// The host's cleanup reads the worker's receipt with its strict parser.
	r, e := cacheoutbox.ParseReceipt(filepath.Base(receipts[0]), data)
	if e != nil {
		t.Fatal(e)
	}
	sum := sha256.Sum256([]byte("native-archive"))
	if r.Schema != 1 || r.AttemptID != s.cfg.AttemptID || r.JobID != m.JobId || r.SourceOutput != m.Outputs[0] || r.SHA256 != hex.EncodeToString(sum[:]) || r.Size != 14 || r.Path != filepath.Base(objects[0]) {
		t.Fatalf("receipt: %+v", r)
	}
	if e = os.RemoveAll(s.cfg.Workspace); e != nil {
		t.Fatal(e)
	}
	body, e := os.ReadFile(objects[0])
	if e != nil || string(body) != "native-archive" {
		t.Fatalf("cleanup lost archive: %q %v", body, e)
	}
	if !strings.Contains(logs.String(), "cache_outbox_preserved") {
		t.Fatal("missing preservation outcome")
	}
}
func TestOnlySuccessfulNativePacksReachOutbox(t *testing.T) {
	for _, mode := range []string{"fail", "missing", "symlink", "compiler", "wrong-command", "wrong-extension", "multiple"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := outboxWorker(t)
			m := packManifest(s, mode)
			switch mode {
			case "symlink":
				target := filepath.Join(s.cfg.Workspace, "source")
				if e := os.WriteFile(target, []byte("untrusted"), 0600); e != nil {
					t.Fatal(e)
				}
				m.Args = append(m.Args, target)
			case "compiler":
				m.JobId = "package_Main"
			case "wrong-command":
				m.Cmd = "/bin/sh"
				m.Args = []string{"-c", "printf native-archive > \"$1\"", "sh", m.Outputs[0]}
			case "wrong-extension":
				m.Outputs[0] = filepath.Join(s.cfg.LakeDir, "Main.olean")
				m.Args[0] = m.Outputs[0]
			case "multiple":
				m.Outputs = append(m.Outputs, filepath.Join(s.cfg.LakeDir, "missing.ltar"))
			}
			if _, e := s.Run(t.Context(), &pb.RunReq{Manifest: m}); e != nil {
				t.Fatal(e)
			}
			if paths := outboxFiles(t, s.cfg.CacheOutboxDir, "*"); len(paths) != 0 {
				t.Fatalf("spooled invalid result: %v", paths)
			}
		})
	}
}
func TestOutboxFailurePreservesSuccessfulPackResult(t *testing.T) {
	s, logs := outboxWorker(t)
	if e := os.Remove(s.cfg.CacheOutboxDir); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(s.cfg.CacheOutboxDir, []byte("blocked"), 0600); e != nil {
		t.Fatal(e)
	}
	r, e := s.Run(t.Context(), &pb.RunReq{Manifest: packManifest(s, "ok")})
	if e != nil || r.ExitCode != 0 || r.ExecutorError != "" || len(r.Outputs) != 1 {
		t.Fatalf("misclassified successful pack: %v %v", r, e)
	}
	if !strings.Contains(logs.String(), "cache_outbox_failed") {
		t.Fatal("missing distinct outbox failure")
	}
}

type failingOutboxReader struct{ sent bool }

func (r *failingOutboxReader) Read(p []byte) (int, error) {
	if !r.sent {
		r.sent = true
		return copy(p, "partial"), nil
	}
	return 0, errors.New("source failed")
}
func TestOutboxCopyFailureIsAtomic(t *testing.T) {
	for _, mode := range []string{"read", "changed", "canceled", "empty"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			var source io.Reader = strings.NewReader("body")
			validate := func() error { return nil }
			ctx := context.Background()
			switch mode {
			case "read":
				source = &failingOutboxReader{}
			case "changed":
				validate = func() error { return errors.New("changed") }
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "empty":
				// The reader of the outbox refuses a receipt of an empty
				// archive, so the writer commits neither.
				source = strings.NewReader("")
			}
			r, e := spoolCacheArchive(ctx, dir, cacheoutbox.Receipt{Schema: cacheoutbox.ReceiptSchema, AttemptID: "s", JobID: "j:ltar"}, source, validate)
			if e == nil || r != nil {
				t.Fatalf("accepted incomplete copy: %+v %v", r, e)
			}
			entries, e := os.ReadDir(dir)
			if e != nil || len(entries) != 0 {
				t.Fatalf("partial publication: %v %v", entries, e)
			}
		})
	}
}
func TestOutboxRejectsUnsafeSourceAndCorruptReuse(t *testing.T) {
	s, _ := outboxWorker(t)
	m := packManifest(s, "ok")
	outside := filepath.Join(s.cfg.Workspace, "outside.ltar")
	if e := os.WriteFile(outside, []byte("body"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(s.cfg.Workspace, filepath.Join(s.cfg.LakeDir, "link")); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{outside, filepath.Join(s.cfg.LakeDir, "link", "outside.ltar"), s.cfg.LakeDir + "/../outside.ltar"} {
		if f, e := openCacheSource(s.cfg.LakeDir, p); e == nil {
			f.Close()
			t.Fatalf("unsafe path %s", p)
		}
	}
	large := filepath.Join(s.cfg.LakeDir, "large.ltar")
	f, e := os.Create(large)
	if e != nil {
		t.Fatal(e)
	}
	if e = f.Truncate(artifactio.MaxSize + 1); e != nil {
		t.Fatal(e)
	}
	f.Close()
	if f, e := openCacheSource(s.cfg.LakeDir, large); e == nil {
		f.Close()
		t.Fatal("oversized source accepted")
	}
	if e = os.WriteFile(m.Outputs[0], []byte("body"), 0600); e != nil {
		t.Fatal(e)
	}
	r, e := s.preserveCachePack(t.Context(), m, m.Cmd, m.Outputs)
	if e != nil || r == nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(s.cfg.CacheOutboxDir, r.Path), []byte("evil"), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = s.preserveCachePack(t.Context(), m, m.Cmd, m.Outputs); e == nil {
		t.Fatal("corrupt object reused")
	}
}
func TestOutboxRejectsWorkspaceAlias(t *testing.T) {
	s, _ := outboxWorker(t)
	for _, p := range []string{filepath.Join(s.cfg.Workspace, "outbox"), filepath.Dir(s.cfg.Workspace), "relative"} {
		cfg := s.cfg
		cfg.CacheOutboxDir = p
		if e := prepareCacheOutbox(&cfg); e == nil {
			t.Fatalf("unsafe outbox %s", p)
		}
	}
	alias := filepath.Join(t.TempDir(), "link")
	if e := os.Symlink(s.cfg.Workspace, alias); e != nil {
		t.Fatal(e)
	}
	cfg := s.cfg
	cfg.CacheOutboxDir = filepath.Join(alias, "outbox")
	if e := prepareCacheOutbox(&cfg); e == nil {
		t.Fatal("aliased workspace outbox")
	}
}
