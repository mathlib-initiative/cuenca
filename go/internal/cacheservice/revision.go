package cacheservice

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/lakemap"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

// Revision maps are stock Lake repository maps, which `lake cache get --repo`
// reads for a commit. One key collects the accepted outputs of every
// published build of that commit, toolchain and platform; a later build's
// rows win. Only this publisher (metadata publisher=native-lake) replaces a
// map, and only the version it read (If-Match). A map of another publisher
// is never changed.
const (
	revisionContentType = "application/vnd.reservoir.outputs+json-lines"
	revisionPublisher   = "native-lake"
	revisionAttempts    = 3
)

var (
	toolchainPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+:[A-Za-z0-9_.-]+$`)
	platformPattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]*$`)
	commitPattern    = regexp.MustCompile(`^[a-f0-9]{40}$`)
)

// RevisionKey is Lake's CacheService.s3RevisionUrl key for --repo and a
// canonical toolchain. The allowed characters need no percent-encoding.
func RevisionKey(repository, platform, toolchain, commit string, fixed bool) (string, error) {
	if !repositoryPattern.MatchString(repository) || !validScope(repository) || !commitPattern.MatchString(commit) {
		return "", fmt.Errorf("invalid native repository revision")
	}
	if !toolchainPattern.MatchString(toolchain) {
		return "", fmt.Errorf("revision maps need a canonical Lean toolchain")
	}
	if !platformPattern.MatchString(platform) {
		return "", fmt.Errorf("invalid cache platform")
	}
	key := "revisions/" + repository
	if platform != "" {
		key += "/pt/" + platform
	}
	if !fixed {
		key += "/tc/" + strings.ReplaceAll(strings.ReplaceAll(toolchain, "/", "--"), ":", "---")
	}
	return key + "/" + commit + ".jsonl", nil
}

// publishRevision merges accepted into the revision map at key. Every
// artifact of accepted must be in the ledger.
func (r *repositoryCache) publishRevision(ctx context.Context, ledger *Ledger, key string, accepted lakemap.Map) (string, error) {
	names, err := accepted.ArtifactNames()
	if err != nil {
		return "", err
	}
	for _, name := range names {
		if _, ok := ledger.Lookup(lakemap.LakeHash(name)); !ok {
			return "", fmt.Errorf("the repository map references an unpublished artifact")
		}
	}
	for attempt := 0; ; attempt++ {
		sha, err := r.mergeRevision(ctx, key, accepted)
		if !errors.Is(err, objectstore.ErrPrecondition) || attempt+1 == revisionAttempts {
			return sha, err
		}
	}
}

func (r *repositoryCache) mergeRevision(ctx context.Context, key string, accepted lakemap.Map) (string, error) {
	merged := accepted
	options := objectstore.PutOptions{IfNoneMatch: true}
	existing, err := r.store.Head(ctx, key)
	switch {
	case errors.Is(err, objectstore.ErrNotFound):
	case errors.Is(err, objectstore.ErrForbidden):
		return "", fmt.Errorf("repository map lookup failed: %w. Check credentials and read access. On AWS S3, the publisher also needs s3:ListBucket to distinguish a missing map", err)
	case err != nil:
		return "", fmt.Errorf("repository map lookup failed: %w", err)
	default:
		prior, err := priorRevision(ctx, r.store, key, existing)
		if err != nil {
			return "", err
		}
		merged = lakemap.Merge(prior, accepted)
		options = objectstore.PutOptions{IfMatch: existing.ETag}
	}
	data := merged.Encode()
	if err := checkMapSize("merged repository map", len(data)); err != nil {
		return "", err
	}
	sha := digest(data)
	options.ContentType = revisionContentType
	if r.public {
		options.CacheControl = "public, no-cache"
	}
	options.Metadata = map[string]string{"publisher": revisionPublisher, "sha256": sha}
	if err := r.store.Put(ctx, key, data, options); err != nil {
		return "", err
	}
	return sha, nil
}

// priorRevision reads the version of the existing map that the conditional
// write replaces, and checks it against its recorded digest.
func priorRevision(ctx context.Context, store objectstore.Store, key string, existing objectstore.Object) (lakemap.Map, error) {
	digestValue := existing.Metadata["sha256"]
	if existing.Metadata["publisher"] != revisionPublisher {
		return lakemap.Map{}, fmt.Errorf("the repository map belongs to another publisher; coordinate the endpoint cutover")
	}
	if existing.ETag == "" || len(existing.ETag) > 1024 || !shaPattern.MatchString(digestValue) {
		return lakemap.Map{}, fmt.Errorf("the repository map lacks its native publisher identity")
	}
	body, object, err := store.Get(ctx, key, existing.ETag)
	if err != nil {
		return lakemap.Map{}, err
	}
	data, err := objectstore.ReadAll(body, lakemap.MaxBytes)
	if err != nil {
		return lakemap.Map{}, err
	}
	if object.ETag != existing.ETag || object.Metadata["publisher"] != revisionPublisher || object.Metadata["sha256"] != digestValue ||
		digest(data) != digestValue {
		return lakemap.Map{}, fmt.Errorf("the repository map differs from its pinned metadata")
	}
	return lakemap.Parse(data)
}
