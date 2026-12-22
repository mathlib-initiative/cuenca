package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

type fakeExports struct{ calls []string }

func (f *fakeExports) Metadata(_ context.Context, attempt, request, accepted string) (json.RawMessage, error) {
	f.calls = append(f.calls, "metadata "+attempt+" "+request+" "+accepted)
	return json.RawMessage(`{"version":1}`), nil
}

func (f *fakeExports) Map(_ context.Context, attempt, request, accepted string, w io.Writer) error {
	f.calls = append(f.calls, "map "+attempt+" "+request+" "+accepted)
	_, err := io.WriteString(w, "\"2026-03-17\"\n")
	return err
}

func (f *fakeExports) Reads(_ context.Context, attempt, request, accepted string, artifacts []string) (json.RawMessage, error) {
	f.calls = append(f.calls, "read "+attempt+" "+strings.Join(artifacts, ","))
	return json.RawMessage(`{"version":1,"artifacts":[]}`), nil
}

func TestCacheAuthorityCarriesTheCommitAndExportsOnlyPublishedCaches(t *testing.T) {
	m := machine("head", envA)
	h := start(t, nativeConfig(), m)
	exports := &fakeExports{}
	h.c.SetCacheExports(exports)
	bad := h.request("bad")
	bad.Commit = "ABC"
	if _, _, err := h.c.Submit(h.agent, bad); !errors.Is(err, ErrRefused) {
		t.Fatalf("invalid commit: %v", err)
	}
	r := h.request("one")
	r.Commit = strings.Repeat("a", 40)
	h.submit(r)
	h.step()
	// A running native attempt is early upload authority, for the publisher only.
	if _, err := h.c.CacheUploads(internalAgent()); !errors.Is(err, ErrForbidden) {
		t.Fatalf("non-publisher: %v", err)
	}
	uploads, err := h.c.CacheUploads(publisher(h))
	if err != nil || len(uploads) != 1 || uploads[0].Attempt != "one-a1" || uploads[0].Machine != "head" || uploads[0].CacheKey != envA {
		t.Fatalf("uploads %+v %v", uploads, err)
	}
	var out bytes.Buffer
	if err := h.c.CacheExport(context.Background(), h.agent, "one", "metadata", nil, &out); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("export before publication: %v", err)
	}
	nativeEnd(m, "one-a1", true)
	h.step()
	record := h.get("one")
	if record.Cache == nil || record.Cache.Commit != r.Commit {
		t.Fatalf("finalization lacks the commit: %+v", record.Cache)
	}
	if uploads, _ := h.c.CacheUploads(publisher(h)); len(uploads) != 0 {
		t.Fatal("a finalizing attempt is no early upload authority")
	}
	if _, err := h.c.AckCache(publisher(h), "one", acknowledgment(record.Cache, "published")); err != nil {
		t.Fatal(err)
	}
	if err := h.c.CacheExport(context.Background(), caller("other", "tauceti"), "one", "metadata", nil, &out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("another owner's export: %v", err)
	}
	if err := h.c.CacheExport(context.Background(), h.agent, "one", "read", make([]string, 17), &out); !errors.Is(err, ErrRefused) {
		t.Fatalf("oversized read: %v", err)
	}
	for _, op := range []string{"metadata", "map"} {
		if err := h.c.CacheExport(context.Background(), h.agent, "one", op, nil, &out); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.c.CacheExport(context.Background(), h.agent, "one", "read", []string{"00000000000000a1.ltar"}, &out); err != nil {
		t.Fatal(err)
	}
	want := "metadata one-a1 one " + envA
	if len(exports.calls) != 3 || exports.calls[0] != want || exports.calls[2] != "read one-a1 00000000000000a1.ltar" {
		t.Fatalf("calls %v", exports.calls)
	}
	other := h.agent
	other.Projects = []string{"rh"}
	if err := h.c.CacheExport(context.Background(), other, "one", "metadata", nil, &out); err == nil {
		t.Fatal("a caller of another project reads the export")
	}
}
