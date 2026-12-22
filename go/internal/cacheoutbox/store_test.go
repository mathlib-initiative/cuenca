package cacheoutbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/lakehash"
)

type attemptFiles struct{ packLog, upper string }

func (a attemptFiles) EarlyFiles(name string) (string, string, error) {
	if name != "req-a1" {
		return "", "", os.ErrNotExist
	}
	return a.packLog, a.upper, nil
}

func testStore(t *testing.T) (*Store, *Outbox, string, attemptFiles) {
	t.Helper()
	o, _ := testOutbox(t)
	root := filepath.Join(o.state, "native-lake-cache", testEnvironment)
	files := attemptFiles{packLog: filepath.Join(o.state, "cache-packs.jsonl"), upper: filepath.Join(root, "builds", "req-a1", "upper")}
	for _, dir := range []string{filepath.Join(root, "artifacts"), files.upper} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewStore(o, root, files)
	if err != nil {
		t.Fatal(err)
	}
	return s, o, root, files
}

func TestStoreDescribesRegularArtifactsOnly(t *testing.T) {
	s, _, root, _ := testStore(t)
	data := []byte("an olean")
	os.WriteFile(filepath.Join(root, "artifacts", testHash+".olean"), data, 0o444)
	os.Symlink("/etc/hosts", filepath.Join(root, "artifacts", testHash+".ilean"))
	out, err := s.Handle(t.Context(), Describe, encode(t, Describe, map[string]any{testHash + ".olean": map[string]any{}, "1111111111111111.c": map[string]any{}}))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]*Descriptor
	json.Unmarshal(out, &answer)
	if d := answer[testHash+".olean"]; d == nil || d.SHA256 != digest(data) || d.Bytes != int64(len(data)) || answer["1111111111111111.c"] != nil {
		t.Fatalf("answer %s", out)
	}
	if _, err := s.Handle(t.Context(), Describe, encode(t, Describe, map[string]any{testHash + ".ilean": map[string]any{}})); err == nil {
		t.Fatal("a link in the store is described")
	}
	for _, name := range []string{"../x", testHash, "0123456789ABCDEF.olean"} {
		if _, err := s.Handle(t.Context(), Describe, encode(t, Describe, map[string]any{name: map[string]any{}})); name != testHash && !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestEarlyDescribeVerifiesTheLakeHashOfUpperBytes(t *testing.T) {
	s, _, _, files := testStore(t)
	good := []byte("a finished pack")
	name := lakehash.Hex(lakehash.Bytes(good)) + ".ltar"
	os.WriteFile(filepath.Join(files.upper, name), good, 0o600)
	os.WriteFile(filepath.Join(files.upper, testHash+".ltar"), []byte("bytes of another hash"), 0o600)
	items := map[string]any{name: map[string]any{"attempt": "req-a1"}, testHash + ".ltar": map[string]any{"attempt": "req-a1"}}
	out, err := s.Handle(t.Context(), Describe, encode(t, Describe, items))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]*Descriptor
	json.Unmarshal(out, &answer)
	if answer[name] == nil || answer[name].SHA256 != digest(good) || answer[testHash+".ltar"] != nil {
		t.Fatalf("answer %s", out)
	}
}

func TestHintsReadWholeLinesAfterTheOffset(t *testing.T) {
	s, _, _, files := testStore(t)
	log := "\n{\"h\":\"0123456789abcdef\",\"n\":42}\n\ngarbage\n{\"h\":\"1111111111111111\",\"n\":7}\n{\"h\":\"22"
	os.WriteFile(files.packLog, []byte(log), 0o600)
	out, err := s.Handle(t.Context(), Hints, encode(t, Hints, map[string]any{"req-a1": map[string]any{"offset": 0}}))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]HintAnswer
	json.Unmarshal(out, &answer)
	a := answer["req-a1"]
	if len(a.Hints) != 2 || a.Hints[0].Hash != testHash || a.Hints[0].Bytes != 42 || a.Hints[1].Next != a.Offset ||
		a.Offset != int64(len(log)-len(`{"h":"22`)) || a.Size != int64(len(log)) {
		t.Fatalf("answer %+v", a)
	}
	if _, err := s.Handle(t.Context(), Hints, encode(t, Hints, map[string]any{"other-a1": map[string]any{"offset": 0}})); err == nil {
		t.Fatal("hints of an attempt that is not running here")
	}
}

// The optional input hash of a pack hint passes; a malformed one drops the line.
func TestHintsCarryTheOptionalInputHash(t *testing.T) {
	s, _, _, files := testStore(t)
	profile, _ := json.Marshal(map[string]string{"cache_key": s.CacheKey(), "catalog_generation": "0123456789abcdef0123456789abcdef"})
	if err := os.WriteFile(filepath.Join(filepath.Dir(files.packLog), "lake-cache-profile.json"), profile, 0600); err != nil {
		t.Fatal(err)
	}
	log := "{\"h\":\"0123456789abcdef\",\"n\":42,\"d\":\"00000000000000ab\",\"s\":\"" + strings.Repeat("a", 64) + "\"}\n" +
		"{\"h\":\"1111111111111111\",\"n\":7,\"d\":\"00000000000000AB\"}\n" +
		"{\"h\":\"2222222222222222\",\"n\":7,\"d\":\"\"}\n" +
		"{\"h\":\"3333333333333333\",\"n\":7}\n"
	os.WriteFile(files.packLog, []byte(log), 0o600)
	out, err := s.Handle(t.Context(), Hints, encode(t, Hints, map[string]any{"req-a1": map[string]any{"offset": 0}}))
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]HintAnswer
	json.Unmarshal(out, &answer)
	a := answer["req-a1"]
	if a.CatalogGeneration == nil || *a.CatalogGeneration != "0123456789abcdef0123456789abcdef" || len(a.Hints) != 2 || a.Hints[0].SHA256 != strings.Repeat("a", 64) || a.Hints[0].Input != "00000000000000ab" || a.Hints[1].Hash != "3333333333333333" || a.Hints[1].Input != "" {
		t.Fatalf("answer %+v", a)
	}
}

func TestStoreUploadSendsOnlyGrantedBytes(t *testing.T) {
	s, o, root, _ := testStore(t)
	server := newObjectServer(t)
	route(o, server.Server, true)
	data := []byte("store artifact")
	os.WriteFile(filepath.Join(root, "artifacts", testHash+".olean"), data, 0o444)
	out, err := s.Handle(t.Context(), Upload, encode(t, Upload, map[string]any{testHash + ".olean": map[string]any{"grant": grantFor(data, "owner/base")}}))
	if err != nil || server.requests() != 1 || string(server.bodies[0]) != string(data) {
		t.Fatalf("upload %s %v", out, err)
	}
	other := grantFor([]byte("other bytes!!!"), "owner/base")
	if _, err := s.Handle(t.Context(), Upload, encode(t, Upload, map[string]any{testHash + ".olean": map[string]any{"grant": other}})); err == nil || server.requests() != 1 {
		t.Fatal("bytes that differ from the grant are sent")
	}
}
