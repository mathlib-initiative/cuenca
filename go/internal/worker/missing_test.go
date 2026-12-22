package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/missing"
	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"google.golang.org/protobuf/proto"
)

// This models a closure larger than the real RPC limit without compiling proof
// modules or allocating their artifacts. The real remote Lean harness separately
// verifies file materialization and output equivalence across several pages.
func TestMissingListBeyondMessageLimitAndWarmCache(t *testing.T) {
	if testing.Short() {
		t.Skip("large missing list")
	}
	const modules = 50000
	prefix := "/head/" + strings.Repeat("long-component/", 15)
	paths := make([]string, 0, modules*5)
	for i := range modules {
		stem := fmt.Sprintf("%sCFSG/Synthetic/AnIntentionallyLongQualifiedModuleName/Module%06d", prefix, i)
		for _, suffix := range []string{".olean", ".olean.server", ".olean.private", ".ir.sig", ".ir"} {
			paths = append(paths, stem+suffix)
		}
	}
	oldSize := proto.Size(&pb.PrecheckResp{Missing: paths})
	if oldSize <= grpcutil.MaxMessageSize {
		t.Fatalf("fixture %d bytes does not exceed RPC limit", oldSize)
	}
	exp := &closure.Expansion{Head: paths, Worker: paths}
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	pc := newPositiveCache(func(string) bool { return false })
	tr := pathmap.New("/head", "/head", "/bin", "/", pathmap.WorkerRoots{Workspace: "/head", LakeDir: "/head", Toolchain: "/bin", ToolchainRoot: "/"})
	req := &pb.PrecheckReq{InventoryVersion: missing.VerifiedVersion}
	seen, pages, packedBytes := 0, 0, 0
	for {
		page, err := s.missingPage(context.Background(), req, exp, pc, tr)
		if err != nil {
			t.Fatal(err)
		}
		if proto.Size(page) >= missing.MaxBytes {
			t.Fatalf("oversized page: %d", proto.Size(page))
		}
		missing, err := missing.Decode(page.PackedMissing)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range missing {
			if seen >= len(paths) || p != paths[seen] {
				t.Fatalf("skipped/reordered candidate at %d", seen)
			}
			// Simulate the stub uploading each page before requesting the next.
			s.inventory.installed(p, nil)
			seen++
		}
		pages++
		packedBytes += len(page.PackedMissing)
		if !page.More {
			break
		}
		if page.NextCursor <= req.Cursor {
			t.Fatal("cursor did not advance")
		}
		req.Cursor = page.NextCursor
	}
	if seen != len(paths) || pages <= 1 {
		t.Fatalf("missing list incomplete: %d/%d in %d pages", seen, len(paths), pages)
	}
	req.Cursor = 0
	warm, err := s.missingPage(context.Background(), req, exp, pc, tr)
	if err != nil || warm.More || len(warm.PackedMissing) > 0 {
		t.Fatalf("warm missing list: %v %v", warm, err)
	}
	t.Logf("modules=%d paths=%d old_bytes=%d packed_bytes=%d pages=%d warm_pages=1", modules, len(paths), oldSize, packedBytes, pages)
}

func TestMissingListRejectsInvalidCursorAndBoundsUnknowns(t *testing.T) {
	s := &Server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	pc := newPositiveCache(func(string) bool { return false })
	if _, err := s.missingPage(context.Background(), &pb.PrecheckReq{Cursor: 1}, &closure.Expansion{}, pc, nil); err == nil {
		t.Fatal("accepted invalid cursor")
	}
	unknown := make([]string, missing.MaxPaths+1)
	for i := range unknown {
		unknown[i] = fmt.Sprintf("/head/node%d.json", i)
	}
	exp := &closure.Expansion{Unknown: unknown}
	page, err := s.missingPage(context.Background(), &pb.PrecheckReq{}, exp, pc, nil)
	if err != nil || len(page.UnknownClosures) != missing.MaxPaths {
		t.Fatalf("unknown page: %v %v", page, err)
	}
	if _, err := s.missingPage(context.Background(), &pb.PrecheckReq{Cursor: 1}, exp, pc, nil); err == nil {
		t.Fatal("accepted changed expansion")
	}
}

// Rebuild the actual schema-1 node expansion between pages. Pagination
// must survive cache eviction and writes that change which candidates exist.
func TestSchema2MissingListSurvivesExpansionEviction(t *testing.T) {
	head, root := t.TempDir(), t.TempDir()
	s, err := New(Config{Workspace: root, LakeDir: root, Toolchain: "/bin", ToolchainRoot: "/"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	hr := &pb.HeadRoots{Workspace: head, LakeHome: head, Toolchain: "/bin", ToolchainRoot: "/"}
	write := func(headPath string, data []byte) {
		t.Helper()
		path := filepath.Join(root, strings.TrimPrefix(headPath, head+string(filepath.Separator)))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeNode := func(path string, node closure.Node) []byte {
		t.Helper()
		data, err := json.Marshal(node)
		if err != nil {
			t.Fatal(err)
		}
		write(path, data)
		return data
	}
	node := closure.Node{Schema: 1, Imports: []closure.Import{}}
	var artifacts []string
	// Five artifact parts per module, enough for more than one page even
	// after every seventh artifact is already present on the worker.
	for i := range 1100 {
		name := fmt.Sprintf("M%04d", i)
		child := filepath.Join(head, name+".json")
		writeNode(child, closure.Node{Schema: 1, Imports: []closure.Import{}})
		var parts []string
		for _, suffix := range []string{".olean", ".olean.server", ".olean.private", ".ir.sig", ".ir"} {
			path := filepath.Join(head, name+suffix)
			parts = append(parts, path)
			artifacts = append(artifacts, path)
			if len(artifacts)%7 == 0 {
				write(path, []byte("present"))
				s.inventory.installed(filepath.Join(root, filepath.Base(path)), nil)
			}
		}
		node.Imports = append(node.Imports, closure.Import{Module: name, Node: child, Arts: [][]string{parts[:3], parts[3:]}})
	}
	jobNode := filepath.Join(head, "Root.json")
	digest := closure.Digest(writeNode(jobNode, node))
	inputs := []string{filepath.Join(head, "present.input"), filepath.Join(head, "missing.input")}
	write(inputs[0], []byte("present"))
	req := &pb.PrecheckReq{HeadRoots: hr, Closure: jobNode, ClosureDigest: digest, Paths: inputs}
	var expected []string
	expected = append(expected, inputs[1])
	for i, path := range artifacts {
		if (i+1)%7 != 0 {
			expected = append(expected, path)
		}
	}
	req.InventoryVersion = missing.VerifiedVersion
	cache := s.closureCacheMgr.getOrCreateCache(hr, s)
	var seen []string
	pages := 0
	for {
		cache.SetExpansionCapacity(0)
		cache.SetExpansionCapacity(closure.DefaultExpansionCapacity)
		page, err := s.Precheck(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if page.InventoryVersion != missing.VerifiedVersion || len(page.Missing) != 0 || len(page.UnknownClosures) != 0 || proto.Size(page) >= missing.MaxBytes {
			t.Fatalf("invalid page: %v", page)
		}
		missing, err := missing.Decode(page.PackedMissing)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, missing...)
		for _, path := range missing {
			write(path, []byte("uploaded"))
			s.inventory.installed(filepath.Join(root, filepath.Base(path)), nil)
		}
		pages++
		if !page.More {
			break
		}
		if page.NextCursor <= req.Cursor {
			t.Fatal("cursor did not advance")
		}
		req.Cursor = page.NextCursor
	}
	slices.Sort(seen)
	slices.Sort(expected)
	if pages < 2 || !slices.Equal(seen, expected) {
		t.Fatalf("missing list differs across eviction: pages=%d got=%d want=%d", pages, len(seen), len(expected))
	}
	for _, path := range artifacts {
		if _, err := os.Stat(filepath.Join(root, filepath.Base(path))); err != nil {
			t.Fatal(err)
		}
	}
	req.Cursor = 0
	warm, err := s.Precheck(t.Context(), req)
	if err != nil || warm.More || len(warm.PackedMissing) != 0 || len(warm.UnknownClosures) != 0 {
		t.Fatalf("warm missing list differs: %v %v", warm, err)
	}
	t.Logf("schema=2 artifacts=%d missing=%d pages=%d warm_missing=0", len(artifacts), len(seen), pages)
}
