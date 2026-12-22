package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/retrymap"
)

// retryExports is an export client that also answers retry maps.
type retryExports struct {
	fakeExports
	data  []byte
	err   error
	asked []retrymap.Binding
}

func (f *retryExports) RetryMap(_ context.Context, b retrymap.Binding) ([]byte, error) {
	f.asked = append(f.asked, b)
	return f.data, f.err
}

func retryConfig() Config {
	cfg := nativeConfig()
	p := cfg.Projects["tauceti"]
	p.WorkerCache = true
	cfg.Projects["tauceti"] = p
	return cfg
}

// retryHarness runs r-a1 of request r on one of two heads and returns the
// harness, the exports and the stored record.
func retryHarness(t *testing.T, change func(*Request)) (*harness, *retryExports, Record) {
	t.Helper()
	h := start(t, retryConfig(), machine("m1", envA), machine("m2", envA))
	exports := &retryExports{}
	h.c.SetCacheExports(exports)
	r := h.request("r")
	if change != nil {
		change(&r)
	}
	h.submit(r)
	h.step()
	record, err := h.store.Load("r")
	if err != nil || record.Current() == nil || record.Current().RetryMapSHA256 != "" || len(exports.asked) != 0 {
		t.Fatalf("first attempt %+v %v asked %v", record.Current(), err, exports.asked)
	}
	return h, exports, record
}

func (h *harness) secondAttempt(first Record) Record {
	h.t.Helper()
	h.m[first.Current().Machine].end("r-a1", "failed", "infrastructure", "executor")
	for range 6 {
		h.step()
		record, err := h.store.Load("r")
		if err != nil {
			h.t.Fatal(err)
		}
		if a := record.Current(); a != nil && a.Name == "r-a2" {
			return record
		}
	}
	h.t.Fatal("no second attempt")
	return Record{}
}

func retryData(t *testing.T, record Record, change func(*retrymap.Binding)) ([]byte, string) {
	t.Helper()
	a := record.Current()
	b := retrymap.Binding{RequestID: "r", Attempt: "r-a1", Project: "tauceti", CacheKey: a.CacheKey, ToolchainSHA256: a.ToolchainSHA256,
		SourceSHA256: record.SourceSHA256, CatalogGeneration: strings.Repeat("7", 32)}
	if change != nil {
		change(&b)
	}
	data, err := retrymap.Encode(b, map[string]string{"00000000000000b1": "00000000000000a1.ltar"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return data, hex.EncodeToString(sum[:])
}

// An infrastructure retry of a publishing request pins the retry map of the
// attempt before it at placement, stores it on its head before the start,
// and sends the same digest again with a repeated start.
func TestInfrastructureRetryPinsAndStagesTheRetryMap(t *testing.T) {
	h, exports, first := retryHarness(t, nil)
	data, digest := retryData(t, first, nil)
	exports.data = data
	for _, m := range h.m {
		m.set(func(f *fake) { f.notHeld = map[string]bool{digest: true}; f.startError = errDown })
	}
	record := h.secondAttempt(first)
	a := record.Current()
	if a.RetryMapSHA256 != digest || len(exports.asked) != 1 || exports.asked[0].Attempt != "r-a1" || exports.asked[0].RequestID != "r" ||
		exports.asked[0].SourceSHA256 != first.SourceSHA256 || exports.asked[0].Project != "tauceti" {
		t.Fatalf("pin %q asked %+v", a.RetryMapSHA256, exports.asked)
	}
	if stored, err := os.ReadFile(h.store.RetryMapPath("r", 2)); err != nil || string(stored) != string(data) {
		t.Fatalf("stored retry map %v", err)
	}
	head := h.m[a.Machine]
	head.set(func(f *fake) { f.startError = nil })
	h.step()
	head.mu.Lock()
	spec, uploaded := head.specs["r-a2"], string(head.uploads[digest])
	head.mu.Unlock()
	if spec.RetryMapSHA256 != digest || uploaded != string(data) || len(exports.asked) != 1 {
		t.Fatalf("spec %q uploaded %v asked %d", spec.RetryMapSHA256, uploaded == string(data), len(exports.asked))
	}
}

// A map of another request, source or attempt, a corrupt answer and a miss
// pin nothing; the retry runs without a retry map.
func TestRetryMapThatDoesNotCheckIsAMiss(t *testing.T) {
	for name, answer := range map[string]func(*testing.T, Record, *retryExports){
		"other request": func(t *testing.T, r Record, e *retryExports) {
			e.data, _ = retryData(t, r, func(b *retrymap.Binding) { b.RequestID = "other" })
		},
		"other source": func(t *testing.T, r Record, e *retryExports) {
			e.data, _ = retryData(t, r, func(b *retrymap.Binding) { b.SourceSHA256 = strings.Repeat("6", 64) })
		},
		"other attempt": func(t *testing.T, r Record, e *retryExports) {
			e.data, _ = retryData(t, r, func(b *retrymap.Binding) { b.Attempt = "r-a0" })
		},
		"corrupt": func(t *testing.T, r Record, e *retryExports) {
			data, _ := retryData(t, r, nil)
			e.data = data[:len(data)-2]
		},
		"missing": func(t *testing.T, r Record, e *retryExports) { e.err = os.ErrNotExist },
		"down":    func(t *testing.T, r Record, e *retryExports) { e.err = ErrUnavailable },
	} {
		t.Run(name, func(t *testing.T) {
			h, exports, first := retryHarness(t, nil)
			answer(t, first, exports)
			record := h.secondAttempt(first)
			if record.Current().RetryMapSHA256 != "" || len(exports.asked) != 1 {
				t.Fatalf("pinned %q asked %d", record.Current().RetryMapSHA256, len(exports.asked))
			}
		})
	}
}

// A clean build never asks for a retry map.
func TestCleanRetryHasNoRetryMap(t *testing.T) {
	h, exports, first := retryHarness(t, func(r *Request) { r.CleanProject = true })
	exports.data, _ = retryData(t, first, nil)
	record := h.secondAttempt(first)
	if record.Current().RetryMapSHA256 != "" || len(exports.asked) != 0 {
		t.Fatalf("clean retry pinned %q asked %d", record.Current().RetryMapSHA256, len(exports.asked))
	}
}
