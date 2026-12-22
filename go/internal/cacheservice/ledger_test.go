package cacheservice

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func entry(hash string, b byte) Entry {
	return Entry{Hash: hash, SHA256: strings.Repeat(string(b), 64), Bytes: 10}
}

func TestLedgerAppendsRecoversATornTailAndRefusesConflicts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "objects.jsonl")
	header := LedgerHeader{Endpoint: "https://a.example", Bucket: "bucket", Scope: "owner/repo"}
	l, err := OpenLedger(path, header)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record([]Entry{entry("00000000000000a1", 'a'), entry("00000000000000a2", 'b'), entry("00000000000000a1", 'a')}); err != nil {
		t.Fatal(err)
	}
	if err := l.Record([]Entry{entry("00000000000000a3", 'c'), entry("00000000000000a1", 'f')}); !errors.Is(err, ErrLedgerConflict) {
		t.Fatalf("conflicting bytes: %v", err)
	}
	if _, ok := l.Lookup("00000000000000a3"); ok {
		t.Fatal("a refused batch records nothing")
	}
	l.Close()
	// An interrupted append leaves a partial line; opening removes it.
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"h":"00000000000000a4","s":"`)
	f.Close()
	l, err = OpenLedger(path, header)
	if err != nil {
		t.Fatal(err)
	}
	if l.Len() != 2 {
		t.Fatalf("entries after recovery: %d", l.Len())
	}
	if e, ok := l.Lookup("00000000000000a2"); !ok || e.SHA256 != strings.Repeat("b", 64) || e.Bytes != 10 {
		t.Fatalf("lookup %+v %v", e, ok)
	}
	if err := l.Record([]Entry{entry("00000000000000a4", 'd')}); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if l, err = OpenLedger(path, header); err != nil || l.Len() != 3 {
		t.Fatalf("reopen after recovery: %v", err)
	}
	l.Close()
	for _, other := range []LedgerHeader{
		{Endpoint: "https://b.example", Bucket: "bucket", Scope: "owner/repo"},
		{Endpoint: "https://a.example", Bucket: "other", Scope: "owner/repo"},
		{Endpoint: "https://a.example", Bucket: "bucket", Scope: "owner/other"},
	} {
		if _, err := OpenLedger(path, other); err == nil {
			t.Errorf("a ledger of another destination is reused: %+v", other)
		}
	}
	// A damaged line before the end is corruption, not a torn tail.
	data, _ := os.ReadFile(path)
	lines := strings.SplitN(string(data), "\n", 3)
	os.WriteFile(path, []byte(lines[0]+"\n{garbage}\n"+lines[2]), 0o600)
	if _, err := OpenLedger(path, header); err == nil {
		t.Fatal("a damaged middle line is refused")
	}
}
