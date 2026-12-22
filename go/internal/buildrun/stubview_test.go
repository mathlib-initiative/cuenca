package buildrun

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/grpcutil"
	"github.com/mathlib-initiative/cuenca/go/internal/hostexec"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// stubRecord is a fake Lake command that saves what a stub of the build
// reads from its environment: the coordinator address and the build
// capability.
func stubRecord(marker string) string {
	return `printf '%s %s' "$LAKE_DIST_COORDINATOR" "$LAKE_DIST_TOKEN" > '` + marker + `'`
}

// Every build has a new capability. Lake gets it for its stubs; no file
// that the build or its workers leave holds it.
func TestBuildCapabilityIsFreshAndStaysOutOfFiles(t *testing.T) {
	dir := t.TempDir()
	var tokens []string
	for i := range 2 {
		marker := filepath.Join(dir, fmt.Sprint("token-", i))
		cfg, workspaces := setup(t, `printf '%s' "$LAKE_DIST_TOKEN" > '`+marker+`'`)
		cfg.HeadWorkerSlots = 1
		result, err := Run(t.Context(), cfg)
		if err != nil || result.State != "succeeded" {
			t.Fatalf("build: %+v %v", result, err)
		}
		token, err := os.ReadFile(marker)
		if err != nil || !hostexec.BuildTokenValid(string(token)) {
			t.Fatalf("Lake got no build capability: %q %v", token, err)
		}
		tokens = append(tokens, string(token))
		read := 0
		for _, root := range []string{cfg.Directory, workspaces.StateDirectory()} {
			// A file that the test cannot read (a lock, a released tree) is
			// skipped; the result directory's own files are all readable.
			_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || !entry.Type().IsRegular() {
					return nil
				}
				if data, err := os.ReadFile(path); err == nil {
					read++
					if bytes.Contains(data, token) {
						t.Errorf("%s holds the build capability", path)
					}
				}
				return nil
			})
		}
		if _, err := os.Stat(filepath.Join(cfg.Directory, "result.json")); err != nil || read < 3 {
			t.Fatalf("the check read %d files: %v", read, err)
		}
	}
	if tokens[0] == tokens[1] {
		t.Fatal("two builds share a capability")
	}
}

// dialAsStub waits for that record and dials the coordinator as a stub of the
// build does. The credentials also reach the build's workers.
func dialAsStub(t *testing.T, marker string) (*grpc.ClientConn, grpc.DialOption) {
	t.Helper()
	var record []byte
	wait(t, func() bool { record, _ = os.ReadFile(marker); return strings.Contains(string(record), " ") })
	address, token, _ := strings.Cut(string(record), " ")
	if !hostexec.BuildTokenValid(token) {
		t.Fatalf("the stubs got no build capability: %q", record)
	}
	credentials := grpcutil.BuildCredentials(token)
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()), credentials)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, credentials
}
