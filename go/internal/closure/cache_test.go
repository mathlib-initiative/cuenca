package closure

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

func identityTranslator() *pathmap.PathTranslator {
	return pathmap.New("/head/ws", "/head/lake", "/head/tc", "/head", pathmap.WorkerRoots{
		Workspace: "/head/ws", LakeDir: "/head/lake", Toolchain: "/head/tc", ToolchainRoot: "/head",
	})
}

func workerTranslator() *pathmap.PathTranslator {
	return pathmap.New("/head/ws", "/head/lake", "/head/tc", "/head", pathmap.WorkerRoots{
		Workspace: "/worker/ws", LakeDir: "/worker/lake", Toolchain: "/worker/tc", ToolchainRoot: "/worker",
	})
}

func mapLoader(nodes map[string]string) Loader {
	return func(workerPath string) ([]byte, error) {
		if data, ok := nodes[workerPath]; ok {
			return []byte(data), nil
		}
		return nil, fmt.Errorf("not found: %s", workerPath)
	}
}

// A diamond: root imports A and B, both import C.
func diamondNodes(root string) map[string]string {
	imp := func(mod, node string, arts ...string) string {
		quoted := make([]string, len(arts))
		for i, a := range arts {
			quoted[i] = fmt.Sprintf("%q", a)
		}
		return fmt.Sprintf(`{"module":%q,"node":%q,"arts":[[%s],[]]}`, mod, node, strings.Join(quoted, ","))
	}
	return map[string]string{
		"/head/lake/root/.lake/dist/closures/p/Root.json": fmt.Sprintf(`{"schema":1,"imports":[%s,%s]}`,
			imp("A", root+"/.lake/dist/closures/p/A.json", root+"/.lake/build/lib/lean/A.olean", root+"/.lake/build/lib/lean/A.olean.server"),
			imp("B", root+"/.lake/dist/closures/p/B.json", root+"/.lake/build/lib/lean/B.olean")),
		"/head/lake/root/.lake/dist/closures/p/A.json": fmt.Sprintf(`{"schema":1,"imports":[%s]}`,
			imp("C", root+"/.lake/dist/closures/p/C.json", root+"/.lake/build/lib/lean/C.olean")),
		"/head/lake/root/.lake/dist/closures/p/B.json": fmt.Sprintf(`{"schema":1,"imports":[%s]}`,
			imp("C", root+"/.lake/dist/closures/p/C.json", root+"/.lake/build/lib/lean/C.olean")),
		"/head/lake/root/.lake/dist/closures/p/C.json": `{"schema":1,"imports":[]}`,
	}
}

func TestCacheParsesNodeOnce(t *testing.T) {
	var loads int64
	loader := func(workerPath string) ([]byte, error) {
		atomic.AddInt64(&loads, 1)
		return []byte(`{"schema":1,"imports":[]}`), nil
	}
	cache := NewCache(identityTranslator(), "/head/lake", loader)
	for i := range 3 {
		exp, err := cache.Expand("/head/lake/test.json")
		if err != nil || exp == nil {
			t.Fatalf("Expand %d: %v %v", i, exp, err)
		}
		if !exp.Complete() || exp.Nodes != 1 || exp.Edges != 0 {
			t.Fatalf("Expand %d: unexpected expansion %+v", i, exp)
		}
	}
	if loads != 1 {
		t.Errorf("loader ran %d times, want 1", loads)
	}
	if cache.Nodes() != 1 || cache.LoaderCalls() != 1 {
		t.Errorf("Nodes()=%d LoaderCalls()=%d, want 1 and 1", cache.Nodes(), cache.LoaderCalls())
	}
}

func TestValidateDigestRejectsParsedNodeReplacement(t *testing.T) {
	path := "/head/lake/root.json"
	files := map[string]string{path: `{"schema":1,"imports":[]}`}
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(files))
	firstDigest := Digest([]byte(files[path]))
	if err := cache.ValidateDigest(path, firstDigest); err != nil {
		t.Fatalf("unparsed node: %v", err)
	}
	if exp, err := cache.Expand(path); err != nil || !exp.Complete() {
		t.Fatalf("initial parse: %v %v", exp, err)
	}
	if err := cache.ValidateDigest(path, firstDigest); err != nil {
		t.Fatalf("same node: %v", err)
	}
	files[path] = `{"schema":1,"imports":[{"module":"New","node":"/head/lake/new.json","arts":[["/head/lake/new.olean"]]}]}`
	if err := cache.ValidateDigest(path, Digest([]byte(files[path]))); err == nil {
		t.Fatal("replacement node reused an older cached graph")
	}
}

func TestCacheConcurrentExpandsShareOneParse(t *testing.T) {
	var loads int64
	loader := func(workerPath string) ([]byte, error) {
		atomic.AddInt64(&loads, 1)
		return []byte(`{"schema":1,"imports":[]}`), nil
	}
	cache := NewCache(identityTranslator(), "/head/lake", loader)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if exp, err := cache.Expand("/head/lake/test.json"); err != nil || exp == nil {
				t.Errorf("Expand: %v %v", exp, err)
			}
		})
	}
	wg.Wait()
	if loads != 1 {
		t.Errorf("loader ran %d times under concurrency, want 1", loads)
	}
}

func TestExpandDiamondVisitsEachNodeOnce(t *testing.T) {
	nodes := diamondNodes("/head/lake/root")
	var loads int64
	loader := func(workerPath string) ([]byte, error) {
		atomic.AddInt64(&loads, 1)
		return mapLoader(nodes)(workerPath)
	}
	cache := NewCache(identityTranslator(), "/head/lake", loader)
	exp, err := cache.Expand("/head/lake/root/.lake/dist/closures/p/Root.json")
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Complete() {
		t.Fatalf("unknown nodes: %v", exp.Unknown)
	}
	if loads != 4 {
		t.Errorf("loader ran %d times, want 4 (one per node)", loads)
	}
	if exp.Nodes != 4 || exp.Edges != 4 {
		t.Errorf("Nodes=%d Edges=%d, want 4 and 4", exp.Nodes, exp.Edges)
	}
	if len(exp.Arts) != 3 {
		t.Errorf("Arts has %d modules, want 3: %v", len(exp.Arts), exp.Arts)
	}
	// C is reached twice but listed once.
	if len(exp.Head) != 4 || len(exp.Worker) != 4 {
		t.Errorf("Head/Worker have %d/%d paths, want 4/4", len(exp.Head), len(exp.Worker))
	}
	if got := exp.Arts["A"]; len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 0 {
		t.Errorf("A arts shape: %v", got)
	}
}

func TestExpandTranslatesOnceAndInternsPaths(t *testing.T) {
	nodes := diamondNodes("/head/lake/root")
	cache := NewCache(workerTranslator(), "/head/lake", mapLoader(map[string]string{
		"/worker/lake/root/.lake/dist/closures/p/Root.json": nodes["/head/lake/root/.lake/dist/closures/p/Root.json"],
		"/worker/lake/root/.lake/dist/closures/p/A.json":    nodes["/head/lake/root/.lake/dist/closures/p/A.json"],
		"/worker/lake/root/.lake/dist/closures/p/B.json":    nodes["/head/lake/root/.lake/dist/closures/p/B.json"],
		"/worker/lake/root/.lake/dist/closures/p/C.json":    nodes["/head/lake/root/.lake/dist/closures/p/C.json"],
	}))
	exp, err := cache.Expand("/head/lake/root/.lake/dist/closures/p/Root.json")
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Complete() {
		t.Fatalf("unknown nodes: %v", exp.Unknown)
	}
	for i := range exp.Head {
		if !strings.HasPrefix(exp.Head[i], "/head/lake/") {
			t.Errorf("head path %q not in head form", exp.Head[i])
		}
		if !strings.HasPrefix(exp.Worker[i], "/worker/lake/") {
			t.Errorf("worker path %q not translated", exp.Worker[i])
		}
		if strings.TrimPrefix(exp.Head[i], "/head/lake/") != strings.TrimPrefix(exp.Worker[i], "/worker/lake/") {
			t.Errorf("head %q and worker %q are not aligned", exp.Head[i], exp.Worker[i])
		}
	}
	for _, groups := range exp.Arts {
		for _, g := range groups {
			for _, p := range g {
				if !strings.HasPrefix(p, "/worker/lake/") {
					t.Errorf("arts path %q not translated", p)
				}
			}
		}
	}
	// The same module reached through A and B shares one interned string.
	c1 := exp.Arts["C"][0][0]
	bytes := cache.Bytes()
	if bytes <= 0 {
		t.Errorf("Bytes()=%d, want > 0", bytes)
	}
	// Expanding again changes nothing in the intern table.
	if _, err := cache.Expand("/head/lake/root/.lake/dist/closures/p/A.json"); err != nil {
		t.Fatal(err)
	}
	if cache.Bytes() != bytes {
		t.Errorf("Bytes() grew from %d to %d on a second expansion of known nodes", bytes, cache.Bytes())
	}
	exp2, _ := cache.Expand("/head/lake/root/.lake/dist/closures/p/A.json")
	if exp2.Arts["C"][0][0] != c1 {
		t.Errorf("C arts differ between expansions")
	}
}

func TestExpandReportsUnknownNodesAndSkipsSubtrees(t *testing.T) {
	nodes := diamondNodes("/head/lake/root")
	delete(nodes, "/head/lake/root/.lake/dist/closures/p/A.json")
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(nodes))
	root := "/head/lake/root/.lake/dist/closures/p/Root.json"
	exp, err := cache.Expand(root)
	if err != nil {
		t.Fatal(err)
	}
	if exp.Complete() || len(exp.Unknown) != 1 || exp.Unknown[0] != "/head/lake/root/.lake/dist/closures/p/A.json" {
		t.Fatalf("Unknown=%v", exp.Unknown)
	}
	// A's arts are known from the root node even though A's node is not.
	if _, ok := exp.Arts["A"]; !ok {
		t.Errorf("A arts missing from a partial expansion")
	}
	// A partial expansion is not kept: once A appears, Expand sees it.
	nodes["/head/lake/root/.lake/dist/closures/p/A.json"] = diamondNodes("/head/lake/root")["/head/lake/root/.lake/dist/closures/p/A.json"]
	exp, err = cache.Expand(root)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Complete() {
		t.Fatalf("still unknown after the node appeared: %v", exp.Unknown)
	}
	// A complete expansion is kept and reused.
	again, _ := cache.Expand(root)
	if again != exp {
		t.Errorf("complete expansion was not reused")
	}
}

func TestExpandUnknownRoot(t *testing.T) {
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(nil))
	exp, err := cache.Expand("/head/lake/root.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.Unknown) != 1 || exp.Unknown[0] != "/head/lake/root.json" || exp.Nodes != 0 {
		t.Errorf("unexpected expansion %+v", exp)
	}
}

func TestExpandRejectsInvalidNodeAsUnknown(t *testing.T) {
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(map[string]string{
		"/head/lake/root.json": `{"schema":1,"imports":[{"module":"X","node":"/etc/passwd.json","arts":[["/head/lake/x.olean"]]}]}`,
	}))
	exp, err := cache.Expand("/head/lake/root.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(exp.Unknown) != 1 || cache.Nodes() != 0 {
		t.Errorf("invalid node must not be cached: Unknown=%v Nodes=%d", exp.Unknown, cache.Nodes())
	}
}

func TestExpansionCapacityAndForget(t *testing.T) {
	nodes := diamondNodes("/head/lake/root")
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(nodes))
	cache.SetExpansionCapacity(1)
	root := "/head/lake/root/.lake/dist/closures/p/Root.json"
	a := "/head/lake/root/.lake/dist/closures/p/A.json"
	first, _ := cache.Expand(root)
	if again, _ := cache.Expand(root); again != first {
		t.Errorf("expansion not reused within capacity")
	}
	cache.Expand(a)
	if again, _ := cache.Expand(root); again == first {
		t.Errorf("expansion survived eviction")
	}
	before := cache.LoaderCalls()
	cache.Forget(a)
	if _, err := cache.Expand(a); err != nil {
		t.Fatal(err)
	}
	if cache.LoaderCalls() != before+1 {
		t.Errorf("Forget did not force a reload: %d -> %d", before, cache.LoaderCalls())
	}
}

func TestExpandDeepChain(t *testing.T) {
	// A chain of 5,000 nodes expands without recursion limits.
	nodes := map[string]string{}
	const depth = 5000
	for i := range depth {
		imports := "[]"
		if i+1 < depth {
			imports = fmt.Sprintf(`[{"module":"M%d","node":"/head/lake/n%d.json","arts":[["/head/lake/m%d.olean"]]}]`, i+1, i+1, i+1)
		}
		nodes[fmt.Sprintf("/head/lake/n%d.json", i)] = fmt.Sprintf(`{"schema":1,"imports":%s}`, imports)
	}
	cache := NewCache(identityTranslator(), "/head/lake", mapLoader(nodes))
	exp, err := cache.Expand("/head/lake/n0.json")
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Complete() || exp.Nodes != depth || len(exp.Head) != depth-1 {
		t.Errorf("Nodes=%d Head=%d Unknown=%d", exp.Nodes, len(exp.Head), len(exp.Unknown))
	}
}
