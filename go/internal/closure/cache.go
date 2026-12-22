package closure

import (
	"fmt"
	"sort"
	"sync"

	"github.com/mathlib-initiative/cuenca/go/internal/pathmap"
)

// Loader reads the bytes of a node from the worker's own filesystem.
type Loader func(workerPath string) ([]byte, error)

// Expansion is the flattened closure of one job node.
type Expansion struct {
	// Arts maps each module in the closure, spelled as its node spells it,
	// to its artifacts with worker-absolute paths. This is the importArts
	// map of a setup file without the module system; Lake resolves
	// module-system setups itself.
	Arts map[string][][]string
	// Head and Worker list every artifact path of the closure once, head
	// form and worker form at the same index.
	Head   []string
	Worker []string
	// Unknown lists the head paths of nodes the loader could not read,
	// sorted. A non-empty list means the expansion is partial.
	Unknown []string
	// Nodes counts the nodes that were walked; Edges counts the import
	// entries seen across them.
	Nodes, Edges int
}

// Complete reports whether every node of the closure was available.
func (e *Expansion) Complete() bool { return len(e.Unknown) == 0 }

// moduleEntry is one import as the cache stores it: paths translated to the
// worker's roots once and interned, shared by every node that imports the
// module (an import's arts are the same in every node).
type moduleEntry struct {
	module     string
	node       string
	workerNode string
	head       [][]string
	worker     [][]string
}

type cachedNode struct {
	digest  string
	imports []*moduleEntry
}

// DefaultExpansionCapacity bounds the complete expansions a Cache keeps so
// that Run can reuse the expansion Precheck computed.
const DefaultExpansionCapacity = 8

type expansionKey struct {
	node string
}

// Cache holds the parsed, translated and interned nodes of one build.
// Each node is parsed once, also under concurrent Expand calls.
type Cache struct {
	mu          sync.Mutex
	tr          *pathmap.PathTranslator
	headLakeDir string
	loader      Loader

	nodes   map[string]*cachedNode  // by head node path
	modules map[string]*moduleEntry // by head node path of the imported module
	parsing map[string]*sync.Mutex  // per-node parse lock

	intern      map[string]string
	internBytes int64
	loaderCalls int64

	expansions map[expansionKey]*Expansion
	expOrder   []expansionKey
	expCap     int
}

// NewCache creates an empty cache. tr translates head paths to the worker's
// roots (the identity on the head), headLakeDir bounds every node path,
// and loader reads node bytes by worker path.
func NewCache(tr *pathmap.PathTranslator, headLakeDir string, loader Loader) *Cache {
	return &Cache{
		tr:          tr,
		headLakeDir: headLakeDir,
		loader:      loader,
		nodes:       make(map[string]*cachedNode),
		modules:     make(map[string]*moduleEntry),
		parsing:     make(map[string]*sync.Mutex),
		intern:      make(map[string]string),
		expansions:  make(map[expansionKey]*Expansion),
		expCap:      DefaultExpansionCapacity,
	}
}

// SetExpansionCapacity sets how many complete expansions the cache keeps.
func (c *Cache) SetExpansionCapacity(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.expCap = n
	c.evictExpansionsLocked()
}

// ValidateDigest rejects replacement of a parsed node within this
// build. Call it after verifying the incoming node bytes against digest,
// before reusing a cached expansion. An unparsed node has no identity yet.
func (c *Cache) ValidateDigest(headNode, digest string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if node, ok := c.nodes[headNode]; ok && node.digest != digest {
		return fmt.Errorf("node %q changed within an immutable build", headNode)
	}
	return nil
}

// Expand walks the closure below headNode with a visited set, one lookup
// per node. Nodes the loader cannot read are reported in Unknown and their
// subtrees are skipped. A complete expansion is kept for reuse; callers must
// not modify the returned value.
func (c *Cache) Expand(headNode string) (*Expansion, error) {
	key := expansionKey{node: headNode}
	c.mu.Lock()
	if exp, ok := c.expansions[key]; ok {
		c.mu.Unlock()
		return exp, nil
	}
	c.mu.Unlock()

	visited := make(map[string]struct{})
	unknown := []string{}
	byModule := make(map[string]*moduleEntry)
	order := []*moduleEntry{}
	edges := 0
	stack := []string{headNode}
	for len(stack) > 0 {
		path := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if _, seen := visited[path]; seen {
			continue
		}
		visited[path] = struct{}{}
		node, err := c.getNode(path)
		if err != nil {
			unknown = append(unknown, path)
			continue
		}
		for _, imp := range node.imports {
			edges++
			if _, ok := byModule[imp.module]; !ok {
				byModule[imp.module] = imp
				order = append(order, imp)
			}
			stack = append(stack, imp.node)
		}
	}

	exp := &Expansion{
		Arts:    make(map[string][][]string, len(order)),
		Unknown: unknown,
		Nodes:   len(visited) - len(unknown),
		Edges:   edges,
	}
	count := 0
	for _, e := range order {
		for _, g := range e.head {
			count += len(g)
		}
	}
	exp.Head = make([]string, 0, count)
	exp.Worker = make([]string, 0, count)
	for _, e := range order {
		exp.Arts[e.module] = e.worker
		for gi, g := range e.head {
			exp.Head = append(exp.Head, g...)
			exp.Worker = append(exp.Worker, e.worker[gi]...)
		}
	}

	sort.Strings(exp.Unknown)
	if exp.Complete() {
		c.mu.Lock()
		if _, ok := c.expansions[key]; !ok {
			c.expansions[key] = exp
			c.expOrder = append(c.expOrder, key)
			c.evictExpansionsLocked()
		}
		c.mu.Unlock()
	}
	return exp, nil
}

func (c *Cache) evictExpansionsLocked() {
	for len(c.expOrder) > c.expCap {
		delete(c.expansions, c.expOrder[0])
		c.expOrder = c.expOrder[1:]
	}
}

// getNode returns the parsed node for a head path, loading and parsing it
// once. Concurrent callers for the same node wait for the first parse.
func (c *Cache) getNode(headNode string) (*cachedNode, error) {
	if !ValidPath(headNode, c.headLakeDir) {
		return nil, fmt.Errorf("node path %q outside lake_dir or contains traversal", headNode)
	}
	c.mu.Lock()
	if n, ok := c.nodes[headNode]; ok {
		c.mu.Unlock()
		return n, nil
	}
	lock, ok := c.parsing[headNode]
	if !ok {
		lock = &sync.Mutex{}
		c.parsing[headNode] = lock
	}
	c.mu.Unlock()

	lock.Lock()
	defer lock.Unlock()

	c.mu.Lock()
	if n, ok := c.nodes[headNode]; ok {
		c.mu.Unlock()
		return n, nil
	}
	c.loaderCalls++
	c.mu.Unlock()

	data, err := c.loader(c.tr.TranslateString(headNode))
	if err != nil {
		return nil, err
	}
	node, err := Parse(data, c.headLakeDir)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	cn := &cachedNode{digest: Digest(data), imports: make([]*moduleEntry, 0, len(node.Imports))}
	for _, imp := range node.Imports {
		entry, ok := c.modules[imp.Node]
		if ok && (entry.module != imp.Module || !equalArts(entry.head, imp.Arts)) {
			return nil, fmt.Errorf("inconsistent node for module %q at %q", imp.Module, imp.Node)
		}
		if !ok {
			entry = &moduleEntry{module: c.internLocked(imp.Module), node: c.internLocked(imp.Node), workerNode: c.internLocked(c.tr.TranslateString(imp.Node))}
			entry.head, entry.worker = c.translateArtsLocked(imp.Arts)
			c.modules[imp.Node] = entry
		}
		cn.imports = append(cn.imports, entry)
	}
	c.nodes[headNode] = cn
	delete(c.parsing, headNode)
	return cn, nil
}

func equalArts(a, b [][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i, g := range a {
		if len(g) != len(b[i]) {
			return false
		}
		for j, p := range g {
			if p != b[i][j] {
				return false
			}
		}
	}
	return true
}

// translateArtsLocked interns both path forms without retaining JSON slices.
func (c *Cache) translateArtsLocked(arts [][]string) (head, worker [][]string) {
	head, worker = make([][]string, len(arts)), make([][]string, len(arts))
	for gi, group := range arts {
		head[gi], worker[gi] = make([]string, len(group)), make([]string, len(group))
		for pi, p := range group {
			head[gi][pi] = c.internLocked(p)
			worker[gi][pi] = c.internLocked(c.tr.TranslateString(p))
		}
	}
	return
}

func (c *Cache) internLocked(s string) string {
	if v, ok := c.intern[s]; ok {
		return v
	}
	c.intern[s] = s
	c.internBytes += int64(len(s))
	return s
}

// Forget drops a parsed node and every kept expansion, so the next Expand
// reads the node again. Nodes are immutable within a build: Forget
// retries loading the same node, not a changed module graph. A new
// graph or artifact layout requires a new build Cache because interned
// module entries remain shared by other parsed nodes.
func (c *Cache) Forget(headNode string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.nodes, headNode)
	delete(c.parsing, headNode)
	c.expansions = make(map[expansionKey]*Expansion)
	c.expOrder = nil
}

// Nodes returns the number of parsed nodes held.
func (c *Cache) Nodes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(len(c.nodes))
}

// Bytes returns the bytes of interned strings held.
func (c *Cache) Bytes() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.internBytes
}

// LoaderCalls returns how many times the loader ran.
func (c *Cache) LoaderCalls() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.loaderCalls
}
