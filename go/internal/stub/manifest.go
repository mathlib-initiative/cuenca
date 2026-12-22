package stub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// jobNode is what the stub keeps of a schema 2 job's node: the digest that
// workers verify, the direct imports' node paths that become the Assign
// hints, and the setup files to upload with the node.
type jobNode struct {
	digest     string
	hints      []string
	imports    int
	setupFiles []string
	bytes      int64
}

// assignHintLimit bounds the node paths that an Assign carries.
const assignHintLimit = 64

// ManifestSchema is the driver manifest schema read by the stub.
// Its job nodes have closure.NodeSchema (LAKE-CONTRACT.md).
const ManifestSchema = 2

// loadManifest reads Lake's JSON manifest into a protobuf Manifest. It reads
// the job's closure node once: it validates the node, computes its digest,
// and takes its direct imports as Assign hints.
func loadManifest(path string, cfg Config) (*pb.Manifest, *jobNode, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read manifest: %w", err)
	}
	var schemaCheck struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &schemaCheck); err != nil {
		return nil, nil, fmt.Errorf("parse manifest schema: %w", err)
	}
	if schemaCheck.SchemaVersion != ManifestSchema {
		return nil, nil, fmt.Errorf("unsupported manifest schema_version %d (this stub speaks v%d)", schemaCheck.SchemaVersion, ManifestSchema)
	}
	return loadManifestV2(data, cfg)
}

// loadManifestV2 decodes a schema 2 manifest and reads its closure node.
func loadManifestV2(data []byte, cfg Config) (*pb.Manifest, *jobNode, error) {
	var raw struct {
		SchemaVersion int               `json:"schema_version"`
		JobID         string            `json:"job_id"`
		Cmd           string            `json:"cmd"`
		Args          []string          `json:"args"`
		Env           map[string]string `json:"env"`
		Cwd           *string           `json:"cwd"`
		Inputs        []string          `json:"inputs"`
		Closure       string            `json:"closure"`
		FillSetup     bool              `json:"fill_setup"`
		Outputs       []string          `json:"outputs"`
	}
	if err := jsonUnmarshal(data, &raw); err != nil {
		return nil, nil, fmt.Errorf("parse manifest v2: %w", err)
	}
	if raw.Cmd == "" {
		return nil, nil, fmt.Errorf("manifest has empty cmd")
	}
	if raw.Closure == "" {
		return nil, nil, fmt.Errorf("schema 2 manifest requires closure")
	}
	// The job node must lie under the head lake_dir.
	if !closure.ValidPath(raw.Closure, cfg.LakeDir) {
		return nil, nil, fmt.Errorf("closure node path %q outside lake_dir or contains traversal", raw.Closure)
	}

	// A missing node on the head is an infrastructure error.
	nodeBytes, err := os.ReadFile(raw.Closure)
	if err != nil {
		return nil, nil, fmt.Errorf("read closure node %s: %w", raw.Closure, err)
	}
	// Every path in the node must lie under lake_dir; reject it before
	// dispatch.
	node, err := closure.Parse(nodeBytes, cfg.LakeDir)
	if err != nil {
		return nil, nil, fmt.Errorf("validate closure node: %w", err)
	}

	if raw.SchemaVersion != ManifestSchema || node.Schema != closure.NodeSchema {
		return nil, nil, fmt.Errorf("manifest schema %d requires a closure node of schema %d", ManifestSchema, closure.NodeSchema)
	}
	jn := &jobNode{
		digest:  closure.Digest(nodeBytes),
		imports: len(node.Imports),
		bytes:   int64(len(nodeBytes)),
	}
	seenHints := make(map[string]bool)
	for _, imp := range node.Imports {
		if seenHints[imp.Node] {
			continue
		}
		seenHints[imp.Node] = true
		if len(jn.hints) >= assignHintLimit {
			break
		}
		hint := imp.Node
		jn.hints = append(jn.hints, hint)
	}
	for _, inp := range raw.Inputs {
		if setupjson.IsSetupJSON(inp) {
			jn.setupFiles = append(jn.setupFiles, inp)
		}
	}
	if raw.FillSetup && len(jn.setupFiles) == 0 {
		return nil, nil, fmt.Errorf("schema 2 manifest has fill_setup but no setup file input")
	}

	m := &pb.Manifest{
		JobId:     raw.JobID,
		Cmd:       raw.Cmd,
		Args:      raw.Args,
		Env:       raw.Env,
		Cwd:       raw.Cwd,
		Inputs:    raw.Inputs,
		Outputs:   raw.Outputs,
		Closure:   raw.Closure,
		FillSetup: raw.FillSetup,
		Schema:    int32(raw.SchemaVersion),
	}
	applyHeadRoots(m, cfg)

	return m, jn, nil
}

// applyHeadRoots adds deployment roots without consulting the process environment.
// Lake supplies absolute compiler paths, so its bin and installation roots come
// from cmd. Omitted or relative cwd values resolve against the build workspace.
func applyHeadRoots(m *pb.Manifest, cfg Config) {
	tc := filepath.Dir(m.Cmd)
	m.Workspace, m.LakeHome, m.Toolchain, m.ToolchainRoot = cfg.Workspace, cfg.LakeDir, tc, filepath.Dir(tc)
	directory := ""
	if m.Cwd != nil {
		directory = *m.Cwd
	}
	if !filepath.IsAbs(directory) && filepath.Base(cfg.LakeDir) == ".lake" {
		directory = filepath.Join(filepath.Dir(cfg.LakeDir), directory)
	}
	directory = cfg.Execution.ResolveDirectory(directory)
	m.Cwd = &directory
}

// canonicalize resolves the symlinks in p. When that fails (for example, the
// path does not exist yet), it returns the cleaned p.
func canonicalize(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return filepath.Clean(p)
}

// jsonUnmarshal decodes one JSON value and rejects unknown fields. Lake owns
// the manifest schema; an unknown field must give an error, not be dropped
// silently.
func jsonUnmarshal(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("manifest must contain exactly one JSON value")
	}
	return nil
}
