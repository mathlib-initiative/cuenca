// Command manifest-capture records a digest of each Lake manifest and then
// executes the real stub with the same manifest. Benchmarks and fixtures use
// it as LAKE_WRAPPED_EXEC to compare declared input sets across schemas
// without keeping every manifest on disk.
//
// Environment:
//
//	CUENCA_CAPTURE_STUB     the executable to exec after capture (required)
//	CUENCA_CAPTURE_LOG      JSON lines file that receives one record per manifest
//	CUENCA_CAPTURE_DIR      optional directory that receives a copy of every
//	                           manifest and, for schema 2, of the job's closure node
//	                           under nodes/<path relative to lake_dir>
//
// The variables avoid the LAKE_DIST_ prefix, which cuenca-build strips from
// the head environment. LAKE_DIST_HEAD_WORKSPACE and LAKE_DIST_HEAD_LAKE_DIR
// name the head roots, as for the stub.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type manifest struct {
	SchemaVersion int      `json:"schema_version"`
	JobID         string   `json:"job_id"`
	Inputs        []string `json:"inputs"`
	Outputs       []string `json:"outputs"`
	Closure       string   `json:"closure"`
	FillSetup     bool     `json:"fill_setup"`
}

type record struct {
	JobID         string  `json:"job_id"`
	Schema        int     `json:"schema_version"`
	ManifestBytes int     `json:"manifest_bytes"`
	InputCount    int     `json:"input_count"`
	UniqueInputs  int     `json:"unique_inputs"`
	InputsSHA256  string  `json:"inputs_sha256"`
	OutputCount   int     `json:"output_count"`
	Closure       string  `json:"closure,omitempty"`
	FillSetup     bool    `json:"fill_setup"`
	SetupBytes    int64   `json:"setup_bytes"`
	CapturedAt    float64 `json:"captured_at"`
}

// digest hashes a path set the way inputs_sha256 is computed: sorted,
// unique, newline-joined.
func digest(paths []string) (string, int) {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	paths = slices.Compact(paths)
	h := sha256.New()
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)), len(paths)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: manifest-capture <manifest.json>")
		os.Exit(2)
	}
	stub := os.Getenv("CUENCA_CAPTURE_STUB")
	if stub == "" {
		fmt.Fprintln(os.Stderr, "manifest-capture: CUENCA_CAPTURE_STUB is unset")
		os.Exit(2)
	}
	if err := capture(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "manifest-capture:", err)
		os.Exit(2)
	}
	if err := syscall.Exec(stub, []string{stub, os.Args[1]}, os.Environ()); err != nil {
		fmt.Fprintln(os.Stderr, "manifest-capture: exec:", err)
		os.Exit(71)
	}
}

func capture(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	// Digest of the declared input set: sorted, unique, newline-joined.
	inputsSHA, unique := digest(m.Inputs)
	r := record{
		JobID: m.JobID, Schema: m.SchemaVersion, ManifestBytes: len(data),
		InputCount: len(m.Inputs), UniqueInputs: unique, InputsSHA256: inputsSHA,
		OutputCount: len(m.Outputs), Closure: m.Closure, FillSetup: m.FillSetup,
		CapturedAt: float64(time.Now().UnixNano()) / 1e9,
	}
	for _, p := range m.Inputs {
		if strings.HasSuffix(p, ".setup.json") || strings.HasSuffix(p, ".irsetup.json") {
			if info, err := os.Stat(p); err == nil {
				r.SetupBytes += info.Size()
			}
		}
	}
	if dir := os.Getenv("CUENCA_CAPTURE_DIR"); dir != "" {
		safe := strings.NewReplacer("/", "_", ":", "_").Replace(m.JobID)
		if len(safe) > 200 {
			// NAME_MAX is 255 bytes; FLT job labels reach 240.
			sum := sha256.Sum256([]byte(m.JobID))
			safe = safe[:160] + "-" + hex.EncodeToString(sum[:8])
		}
		if err := os.WriteFile(filepath.Join(dir, safe+".json"), data, 0o600); err != nil {
			return err
		}
		// Schema 2: keep the job's node and its small setup files too, so the
		// fill can be replayed after the build released the workspace.
		if m.SchemaVersion == 2 && m.Closure != "" {
			lakeDir := os.Getenv("LAKE_DIST_HEAD_LAKE_DIR")
			copyUnder := func(sub, src string) error {
				rel, err := filepath.Rel(lakeDir, src)
				if lakeDir == "" || err != nil || strings.HasPrefix(rel, "..") {
					return nil
				}
				content, err := os.ReadFile(src)
				if err != nil {
					return err
				}
				dst := filepath.Join(dir, sub, rel)
				if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
					return err
				}
				return os.WriteFile(dst, content, 0o600)
			}
			if err := copyUnder("nodes", m.Closure); err != nil {
				return err
			}
			for _, p := range m.Inputs {
				if strings.HasSuffix(p, ".setup.json") || strings.HasSuffix(p, ".irsetup.json") {
					if err := copyUnder("setups", p); err != nil {
						return err
					}
				}
			}
		}
	}
	if logPath := os.Getenv("CUENCA_CAPTURE_LOG"); logPath != "" {
		line, err := json.Marshal(r)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.Write(append(line, '\n')); err != nil {
			return err
		}
	}
	return nil
}
