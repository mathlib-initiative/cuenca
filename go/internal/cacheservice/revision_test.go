package cacheservice

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

func TestMissingRevisionMapPermissions(t *testing.T) {
	for _, status := range []int{404, 403} {
		var puts atomic.Int32
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case "HEAD":
				w.WriteHeader(status)
			case "PUT":
				if r.Header.Get("If-None-Match") != "*" {
					t.Error("not a conditional create")
				}
				puts.Add(1)
				w.WriteHeader(200)
			default:
				t.Error("unexpected operation")
			}
		}))
		store, err := objectstore.New(objectstore.Config{Endpoint: srv.URL, Region: "eu-west-2",
			Bucket: "example-cache", AccessKey: "example", SecretKey: "example-only", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		repo := repositoryCache{store: store}
		_, err = repo.mergeRevision(t.Context(), "revisions/owner/repo/example.jsonl", mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`))
		srv.Close()
		if status == 404 && (err != nil || puts.Load() != 1) {
			t.Errorf("HEAD %d, conditional writes %d, error %v", status, puts.Load(), err)
		}
		if status == 403 && (err == nil || !strings.Contains(err.Error(), "s3:ListBucket") || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "example-cache") || puts.Load() != 0) {
			t.Errorf("HEAD %d, conditional writes %d, error %v", status, puts.Load(), err)
		}
	}
}
