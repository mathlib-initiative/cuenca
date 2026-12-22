package stub

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/zstdpool"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
	"golang.org/x/sync/errgroup"
)

// transferEach runs fn over paths with bounded parallelism and sums the byte
// counts. The first error cancels the remaining transfers. A job often misses
// dozens of small .olean files, so serial transfers would spend most of their
// time on round trips.
func transferEach(ctx context.Context, paths []string,
	fn func(ctx context.Context, path string) (int64, error)) (int64, error) {

	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(transferConcurrency)
	var total atomic.Int64
	for _, p := range paths {
		g.Go(func() error {
			n, err := fn(ctx, p)
			total.Add(n)
			return err
		})
	}
	err := g.Wait()
	return total.Load(), err
}

// uploadFromHead streams each head-side file to the assigned worker's
// /artifact endpoint. The body is zstd-encoded, which compresses .olean files
// typically 3×.
func uploadFromHead(ctx context.Context, client *http.Client, blobAddr string,
	hr *pb.HeadRoots, paths []string) (int64, error) {
	totals, err := uploadFromHeadVerified(ctx, client, blobAddr, hr, paths, nil)
	return totals.sent, err
}

// uploadTotals counts head uploads by the worker's reply. sent is the size of
// the files whose bodies the worker read. Restored and shared uploads sent no
// body: the worker already held or obtained the same verified content.
type uploadTotals struct {
	sent                    int64
	restored, restoredBytes int64
	shared, sharedBytes     int64
}

func (t *uploadTotals) add(origin string, size int64) {
	switch origin {
	case inputcache.OriginRestored:
		t.restored++
		t.restoredBytes += size
	case inputcache.OriginShared:
		t.shared++
		t.sharedBytes += size
	default:
		t.sent += size
	}
}

func uploadFromHeadVerified(ctx context.Context, client *http.Client, blobAddr string, hr *pb.HeadRoots, paths []string, descriptors map[string]inputcache.Descriptor) (uploadTotals, error) {
	var mu sync.Mutex
	var totals uploadTotals
	_, err := transferEach(ctx, paths, func(ctx context.Context, path string) (int64, error) {
		var d *inputcache.Descriptor
		if value, ok := descriptors[path]; ok {
			d = &value
		}
		n, origin, err := uploadOneVerified(ctx, client, blobAddr, hr, path, d)
		if err == nil {
			mu.Lock()
			totals.add(origin, n)
			mu.Unlock()
		}
		return 0, err
	})
	return totals, err
}

func uploadOne(ctx context.Context, client *http.Client, blobAddr string,
	hr *pb.HeadRoots, headPath string) (int64, error) {
	n, _, err := uploadOneVerified(ctx, client, blobAddr, hr, headPath, nil)
	return n, err
}

// uploadOneVerified returns the file size and the worker's origin for it. For
// a file with a descriptor, or any cache-eligible file, it asks the worker to
// share the input and sends Expect: 100-continue, so the worker can answer
// before the body is sent. The origin header is read only in reply to that
// request; a worker that does not send it read the body, which is
// OriginReceived.
func uploadOneVerified(ctx context.Context, client *http.Client, blobAddr string, hr *pb.HeadRoots, headPath string, d *inputcache.Descriptor) (int64, string, error) {
	rel, err := relUnderLakeDir(headPath, hr.LakeHome)
	if err != nil {
		return 0, "", fmt.Errorf("path %s: %w", headPath, err)
	}
	root, err := os.OpenRoot(hr.LakeHome)
	if err != nil {
		return 0, "", err
	}
	f, size, err := artifactio.OpenRegular(root, rel)
	root.Close()
	if err != nil {
		return 0, "", fmt.Errorf("open %s: %w", headPath, err)
	}
	// A body the worker did not ask for keeps the HTTP/2 request writer
	// waiting for 100 Continue. Cancelling on return releases that writer.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Compress through a pipe, so the body is a stream without a
	// Content-Length, which HTTP/2 does not require.
	pr, pw := io.Pipe()
	defer pr.Close()
	go func() {
		defer f.Close()
		enc := zstdpool.GetEncoder(pw)
		_, err := io.Copy(enc, f)
		if cerr := zstdpool.PutEncoder(enc); err == nil {
			err = cerr
		}
		_ = pw.CloseWithError(err) // err==nil → normal EOF for the reader
	}()
	target := strings.TrimRight(blobAddr, "/") + "/artifact/" + url.PathEscape(rel)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, pr)
	if err != nil {
		pr.Close() // unblocks the compressor goroutine
		return 0, "", err
	}
	if d == nil && inputcache.Eligible(headPath) {
		req.Header.Set(artifactio.RawSizeHeader, strconv.FormatInt(size, 10))
		req.Header.Set(inputcache.ShareHeader, "1")
		req.Header.Set("Expect", "100-continue")
	}
	if d != nil {
		req.Header.Set(inputcache.DigestHeader, d.SHA256)
		req.Header.Set(inputcache.SizeHeader, strconv.FormatInt(d.Size, 10))
		req.Header.Set(inputcache.ShareHeader, "1")
		req.Header.Set("Expect", "100-continue")
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set(attemptid.Header, hr.AttemptId)
	req.Header.Set("X-Head-Workspace", hr.Workspace)
	req.Header.Set("X-Head-Lake-Dir", hr.LakeHome)
	req.Header.Set("X-Head-Toolchain", hr.Toolchain)
	req.Header.Set("X-Head-Toolchain-Root", hr.ToolchainRoot)
	r, err := client.Do(req)
	if err != nil {
		return 0, "", fmt.Errorf("PUT %s: %w", target, err)
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		// Error bodies carry the worker's rejection reason. Bound the read and
		// quote it so an untrusted response cannot inject multiline log entries.
		detail, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
		return 0, "", fmt.Errorf("PUT %s: status %d: %q", target, r.StatusCode, strings.TrimSpace(string(detail)))
	}
	_, _ = io.Copy(io.Discard, r.Body)
	origin := inputcache.OriginReceived
	if req.Header.Get(inputcache.ShareHeader) == "1" {
		switch value := r.Header.Get(inputcache.OriginHeader); value {
		case inputcache.OriginRestored, inputcache.OriginShared:
			origin = value
		}
	}
	// Count uncompressed bytes (the file size).
	return size, origin, nil
}

// downloadOutputs streams the outputs from the worker to the head's
// filesystem. It accepts zstd, and decodes the body when the worker
// compressed it.
func downloadOutputs(ctx context.Context, client *http.Client, blobAddr, lakeDir string,
	headPaths []string, attemptID string) (int64, error) {
	return transferEach(ctx, headPaths, func(ctx context.Context, headPath string) (int64, error) {
		return downloadOne(ctx, client, blobAddr, lakeDir, headPath, attemptID)
	})
}

func downloadOne(ctx context.Context, client *http.Client, blobAddr, lakeDir, headPath, attemptID string) (int64, error) {
	rel, err := relUnderLakeDir(headPath, lakeDir)
	if err != nil {
		return 0, fmt.Errorf("output %s: %w", headPath, err)
	}
	target := strings.TrimRight(blobAddr, "/") + "/artifact/" + url.PathEscape(rel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept-Encoding", "zstd")
	req.Header.Set(attemptid.Header, attemptID)
	r, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("GET %s: %w", target, err)
	}
	defer r.Body.Close()
	if r.StatusCode/100 != 2 {
		return 0, fmt.Errorf("GET %s: status %d", target, r.StatusCode)
	}
	var src io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "zstd") {
		dec, err := zstdpool.GetDecoder(r.Body)
		if err != nil {
			return 0, fmt.Errorf("zstd decoder: %w", err)
		}
		defer zstdpool.PutDecoder(dec)
		src = dec
	}
	body, err := artifactio.ExactReader(src, r.Header.Get(artifactio.RawSizeHeader))
	if err != nil {
		return 0, err
	}
	return artifactio.WriteFile(headPath, body)
}

func relUnderLakeDir(headPath, lakeDir string) (string, error) {
	lakeDir = strings.TrimRight(lakeDir, "/")
	if lakeDir == "" {
		return "", fmt.Errorf("lake_dir is not set")
	}
	if headPath == lakeDir {
		return "", fmt.Errorf("lake_dir itself is not an artifact")
	}
	if !strings.HasPrefix(headPath, lakeDir+"/") {
		return "", fmt.Errorf("not under lake_dir %q", lakeDir)
	}
	return headPath[len(lakeDir)+1:], nil
}
