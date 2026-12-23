package cacheservice

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

func TestPublicationUsesOnlyItsProjectStore(t *testing.T) {
	for _, name := range []string{"private", "public"} {
		t.Run(name, func(t *testing.T) {
			f, job := publishedInStore(t, name)
			// Existing ledger entries need no object metadata or network scan.
			f.store.Set("artifacts/owner/repo/00000000000000a1.art", f.hosts.head["00000000000000a1.ltar"], nil)
			revision, _ := RevisionKey("owner/repo", f.config.Platform, job.Toolchain, commit, false)
			f.store.BeforePut = func(key string) {
				if key != revision {
					t.Errorf("unexpected write: %s", key)
				}
				for _, hash := range []string{"00000000000000a1", "00000000000000a2", "00000000000000a3"} {
					if _, ok := f.store.Object("artifacts/owner/repo/" + hash + ".art"); !ok {
						t.Errorf("map precedes artifact %s", hash)
					}
				}
			}
			f.store.Fail["put"] = fmt.Errorf("map unavailable")
			f.once()
			if len(f.acks("published")) != 0 {
				t.Fatal("acknowledged before the map write")
			}
			f.once()
			if len(f.acks("published")) != 1 {
				t.Fatalf("publication did not recover: %+v", f.controller.acks)
			}
			// One HEAD per map attempt, no HEAD or GET for any artifact.
			if f.store.Calls["head"] != 2 || f.store.Calls["get"] != 0 || f.store.Calls["upload"] != 2 {
				t.Fatalf("publication scanned or recopied artifacts: %v", f.store.Calls)
			}
			for _, key := range []string{"artifacts/owner/repo/00000000000000a2.art", revision} {
				object, err := f.store.Head(context.Background(), key)
				want := ""
				if name == "public" {
					want = objectstore.ArtifactCacheControl
					if key == revision {
						want = "public, no-cache"
					}
				}
				if err != nil || object.CacheControl != want {
					t.Fatalf("%s caching: %+v, %v", key, object, err)
				}
			}
			h, err := f.service.Handler()
			if err != nil {
				t.Fatal(err)
			}
			destination := f.config.Stores[name]
			prefix := destination.Endpoint + "/" + destination.Bucket + "/artifacts/owner/repo/"
			w := serve(t, h, "GET", "/artifacts/owner/repo/00000000000000a1.art", "10.79.0.20", "", "")
			if w.Code != http.StatusFound || !strings.HasPrefix(w.Header().Get("Location"), prefix) {
				t.Fatalf("gateway chose another store: %d %v", w.Code, w.Header())
			}
			query := "?request_id=" + job.RequestID + "&accepted_map_sha256=" + f.acks("published")[0].AcceptedMapSHA256
			w = serve(t, f.service.ExportHandler(headerRole), "POST", "/v1/publications/"+job.Attempt+"/read"+query, "127.0.0.1", servicetls.RoleController, `{"artifacts":["00000000000000a1.ltar"]}`)
			var reads struct {
				Artifacts []grant `json:"artifacts"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reads) != nil || len(reads.Artifacts) != 1 || !strings.HasPrefix(reads.Artifacts[0].URL, prefix) {
				t.Fatalf("export chose another store: %d %s", w.Code, w.Body)
			}
			for other, store := range f.stores {
				if other != name && len(store.(*objectstore.Memory).Calls) != 0 {
					t.Fatalf("publication used unselected store %s", other)
				}
			}
		})
	}
}

func TestStoreCutoverKeepsTheLedgerAndNeedsOnlyMapMetadata(t *testing.T) {
	f, job := publishedInStore(t, "public")
	revision, _ := RevisionKey("owner/repo", f.config.Platform, job.Toolchain, commit, false)
	prior := mapOf(t, `["00000000000000a1","00000000000000a1.ltar"]`).Encode()
	f.store.Set(revision, prior, nil)
	f.store.Set("artifacts/owner/repo/00000000000000a1.art", f.hosts.head["00000000000000a1.ltar"], nil)
	// Changing the signing region must reuse the local ledger without scanning objects.
	f.service.Close()
	destination := f.config.Stores["public"]
	destination.Region = "eu-west-2"
	f.config.Stores["public"] = destination
	reopened, err := New(f.config, f.stores, f.controller, f.hosts, f.service.log)
	if err != nil {
		t.Fatal(err)
	}
	f.service = reopened
	t.Cleanup(reopened.Close)
	if len(f.store.Calls) != 0 {
		t.Fatalf("ledger reload consulted objects: %v", f.store.Calls)
	}
	f.once()
	if len(f.acks("published")) != 0 || !strings.Contains(f.acks("retryable")[0].Error, "publisher") {
		t.Fatalf("map without metadata accepted: %+v", f.controller.acks)
	}
	f.store.Set(revision, prior, map[string]string{"publisher": revisionPublisher, "sha256": digest(prior)})
	f.once()
	if len(f.acks("published")) != 1 {
		t.Fatalf("restored map did not publish: %+v", f.controller.acks)
	}
	if f.store.Calls["upload"] != 2 {
		t.Fatalf("expected only the two new artifacts after restart: %v", f.store.Calls)
	}
	// Changing config alone must never reuse the old ledger in another bucket.
	changed := f.config.Stores["public"]
	changed.Bucket = "different-bucket"
	f.config.Stores["public"] = changed
	if service, err := New(f.config, f.stores, f.controller, f.hosts, f.service.log); err == nil {
		service.Close()
		t.Fatal("changed destination reused the existing ledger")
	}
	if !exists(filepath.Join(f.config.State, "projects", "rh", "objects.jsonl")) {
		t.Fatal("ledger disappeared")
	}
}

func TestOpenSignsForEachConfiguredStore(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	f.service.Close()
	f.config.Projects["docs"] = Project{Store: "public", Scope: "owner/docs", RevisionMaps: true}

	keys := filepath.Join(f.dir, "keys.json")
	if err := os.WriteFile(keys, []byte(`{"access_key":"example-access","secret_key":"example-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	// Supply the operator's JSON field names independently of StoreConfig's tags.
	input := struct {
		Config
		Stores map[string]map[string]any `json:"stores"`
	}{f.config, map[string]map[string]any{}}
	for name, region := range map[string]string{"private": "eu-west-2", "public": "us-east-2"} {
		store := f.config.Stores[name]
		input.Stores[name] = map[string]any{"endpoint": store.Endpoint, "bucket": store.Bucket,
			"credentials_file": keys, "public": store.Public, "region": region}
	}
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "cache.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := Open(config, tls.Certificate{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	for project, region := range map[string]string{"rh": "eu-west-2", "docs": "us-east-2"} {
		raw, err := service.repository(project).store.PresignGet(t.Context(), "test", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal("invalid presigned URL")
		}
		credential := u.Query().Get("X-Amz-Credential")
		if !strings.HasPrefix(credential, "example-access/") || !strings.HasSuffix(credential, "/"+region+"/s3/aws4_request") {
			t.Errorf("%s: expected a URL signed with the configured access key for %s", project, region)
		}
	}
}

func TestConfigRequiresProjectStoresAndPrivateBuildRecords(t *testing.T) {
	f := newFixture(t, Project{Scope: "owner/repo"}, mapOf(t))
	for _, name := range []string{"invalid region", "missing project store", "public without maps", "public records", "duplicate location", "aliased public location"} {
		t.Run(name, func(t *testing.T) {
			var c Config
			data, _ := json.Marshal(f.config)
			if err := json.Unmarshal(data, &c); err != nil {
				t.Fatal(err)
			}
			p := c.Projects["rh"]
			switch name {
			case "invalid region":
				store := c.Stores[p.Store]
				store.Region = "eu west"
				c.Stores[p.Store] = store
			case "missing project store":
				p.Store = "absent"
			case "public without maps":
				p.Store = "public"
			case "public records":
				c.BuildRecordsStore = "public"
			case "duplicate location":
				c.Stores["duplicate"] = c.Stores["private"]
			case "aliased public location":
				alias := c.Stores["public"]
				alias.Endpoint = "https://OBJECTS.EXAMPLE.ORG:443/"
				alias.Public = false
				c.Stores["alias"] = alias
				c.BuildRecordsStore = "alias"
			}
			c.Projects["rh"] = p
			if err := c.Validate(); err == nil {
				t.Fatal("invalid store configuration accepted")
			}
		})
	}
}
