package worker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mathlib-initiative/cuenca/go/internal/artifactio"
	"github.com/mathlib-initiative/cuenca/go/internal/attemptid"
	"github.com/mathlib-initiative/cuenca/go/internal/closure"
	"github.com/mathlib-initiative/cuenca/go/internal/inputcache"
	"github.com/mathlib-initiative/cuenca/go/internal/setupjson"
	"github.com/mathlib-initiative/cuenca/go/internal/zstdpool"
	pb "github.com/mathlib-initiative/cuenca/go/proto/cuencapb"
)

// setupUploadLimit bounds decoded setup uploads before path translation.
const setupUploadLimit = setupjson.MaxBytes

// handleArtifact serves GET and PUT under /artifact/<rel>. rel is relative to
// lake_dir; a path that leaves lake_dir is refused.
func (s *Server) handleArtifact(w http.ResponseWriter, r *http.Request) {
	if err := s.checkAttempt(r.Header.Get(attemptid.Header)); err != nil {
		http.Error(w, err.Error(), http.StatusPreconditionFailed)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/artifact/")
	abs, err := resolveUnderLakeDir(s.cfg.LakeDir, rel)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		// A head downloading a tentative result may read it directly.
		// A peer must see an accepted copy, even with a stale location hint.
		if r.Header.Get(artifactio.AcceptedHeader) == "1" {
			if s.inventory.get(abs).phase != ready {
				http.Error(w, "unaccepted artifact", http.StatusPreconditionFailed)
				return
			}
			w.Header().Set(artifactio.AcceptedHeader, "1")
		}
		s.streamArtifactGET(w, r, rel)
	case http.MethodPut:
		if s.cfg.HeadWorker {
			// These are the head's own files. Lake and this worker's jobs
			// write them; no peer or stub uploads into them.
			http.Error(w, "the head's files accept no uploads", http.StatusForbidden)
			return
		}
		s.streamArtifactPUT(w, r, rel, abs)
	default:
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}
}

// resolveUnderLakeDir turns a head-relative rel path into a concrete
// absolute path under lake_dir, refusing any "." / ".." / absolute traversal.
func resolveUnderLakeDir(lakeDir, rel string) (string, error) {
	if rel == "" || strings.HasPrefix(rel, "/") {
		return "", errors.New("bad artifact path")
	}
	for seg := range strings.SplitSeq(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errors.New("bad artifact path")
		}
	}
	abs := filepath.Join(lakeDir, rel)
	clean := filepath.Clean(abs)
	root := filepath.Clean(lakeDir)
	if !strings.HasPrefix(clean, root+string(filepath.Separator)) && clean != root {
		return "", errors.New("bad artifact path")
	}
	return clean, nil
}

// artifactRel gives the path below lake_dir of a file that a job names by its
// worker path. artifactRoot then resolves its links.
func (s *Server) artifactRel(workerPath string) (string, error) {
	rel, err := filepath.Rel(s.cfg.LakeDir, s.hostPath(workerPath))
	if err != nil || !filepath.IsLocal(rel) || rel == "." {
		return "", errors.New("path is not under lake_dir")
	}
	return rel, nil
}

// readArtifact reads a bounded regular file of lake_dir. No link leads out of
// lake_dir.
func (s *Server) readArtifact(workerPath string) ([]byte, error) {
	rel, err := s.artifactRel(workerPath)
	if err != nil {
		return nil, err
	}
	f, size, err := artifactio.OpenRegular(s.artifactRoot, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, size))
}

// streamArtifactGET serves a file from disk. It compresses the body with zstd
// while it streams when the client accepts zstd, and sends it unchanged
// otherwise.
func (s *Server) streamArtifactGET(w http.ResponseWriter, r *http.Request, rel string) {
	f, size, err := artifactio.OpenRegular(s.artifactRoot, rel)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	// A build may still modify the file. Never stream beyond its opened size.
	body := io.NewSectionReader(f, 0, size)
	w.Header().Set(artifactio.RawSizeHeader, strconv.FormatInt(size, 10))
	w.Header().Set("Content-Type", "application/octet-stream")

	if hasZstdEncoding(r.Header.Values("Accept-Encoding")...) {
		// The length after compression is unknown, so the response has no
		// Content-Length, which HTTP/2 does not require.
		w.Header().Set("Content-Encoding", "zstd")
		enc := zstdpool.GetEncoder(w)
		n, err := io.Copy(enc, body)
		if cerr := zstdpool.PutEncoder(enc); err == nil {
			err = cerr
		}
		if err != nil {
			// The header is sent already, so no error can reach the client.
			s.log.Warn("artifact get streaming error", "path", rel, "error", err)
		}
		// Count uncompressed bytes.
		s.bytesArtifactsOut.Add(n)
		s.artifactsServed.Add(1)
		return
	}

	// Uncompressed: an HTTP/1.1 connection needs Content-Length for
	// keep-alive.
	w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
	n, err := io.Copy(w, body)
	if err != nil {
		s.log.Warn("artifact get streaming error", "path", rel, "error", err)
	}
	s.bytesArtifactsOut.Add(n)
	s.artifactsServed.Add(1)
}

// streamArtifactPUT streams a body into a temporary file before publication.
// Setup files pass through a bounded streaming JSON translator.
func (s *Server) streamArtifactPUT(w http.ResponseWriter, r *http.Request, headRel, workerAbs string) {
	if inputcache.Eligible(headRel) {
		state, err := s.inventory.reserve(workerAbs)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if r.Header.Get(inputcache.DigestHeader) == "" && r.Header.Get(artifactio.RawSizeHeader) == "" && state.phase == ready {
			http.Error(w, "unmarked overwrite of ready input", http.StatusConflict)
			return
		}
	}
	if r.Header.Get(inputcache.ShareHeader) == "1" && inputcache.Eligible(headRel) {
		s.sharedInputPUT(w, r, headRel)
		return
	}
	body := io.Reader(http.MaxBytesReader(w, r.Body, artifactio.MaxSize))
	if hasZstdEncoding(r.Header.Values("Content-Encoding")...) {
		dec, err := zstdpool.GetDecoder(body)
		if err != nil {
			http.Error(w, "zstd decoder: "+err.Error(), http.StatusBadRequest)
			return
		}
		defer zstdpool.PutDecoder(dec)
		body = dec
	}

	limit := artifactio.MaxSize
	if setupjson.IsSetupJSON(headRel) {
		limit = setupUploadLimit
	}
	body = artifactio.LimitReader(body, limit)

	// Setup file content needs path translation before publication.
	if setupjson.IsSetupJSON(headRel) {
		if r.Header.Get(inputcache.DigestHeader) != "" {
			http.Error(w, "setup files are not cacheable raw inputs", http.StatusBadRequest)
			return
		}
		hr, ok := readHeadRootsHeader(r)
		if !ok {
			http.Error(w, "missing X-Head-* headers for setup.json", http.StatusBadRequest)
			return
		}
		n, err := inputcache.WriteIn(r.Context(), s.artifactRoot, headRel, func(w io.Writer) error {
			b := bufio.NewWriterSize(w, 64<<10)
			if err := setupjson.TranslateStream(b, body, s.translatorFor(hr)); err != nil {
				return err
			}
			return b.Flush()
		})
		if err != nil {
			if errors.Is(err, artifactio.ErrTooLarge) {
				artifactWriteError(w, err)
				return
			}
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.bytesUploadedIn.Add(n)
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Other files stream into a temporary file, which is then renamed. The
	// digest branch serves stubs that do not send the share header
	// (sharedInputPUT); remove it once no such stub remains.
	var n int64
	var err error
	digest := r.Header.Get(inputcache.DigestHeader)
	if digest != "" {
		size, e := strconv.ParseInt(r.Header.Get(inputcache.SizeHeader), 10, 64)
		d := inputcache.Descriptor{Path: headRel, SHA256: digest, Size: size}
		if e != nil || d.Validate() != nil {
			http.Error(w, "invalid input identity", http.StatusBadRequest)
			return
		}
		var stored bool
		n, stored, err = s.inputCache.ReceiveIn(r.Context(), d, s.artifactRoot, headRel, body)
		if err == nil {
			s.inventory.installed(workerAbs, &d)
		}
		if stored {
			s.inputCacheStores.Add(1)
		}
	} else {
		raw := r.Header.Get(artifactio.RawSizeHeader)
		if raw != "" {
			body, err = artifactio.ExactReader(body, raw)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}

		n, err = inputcache.InstallIn(r.Context(), s.artifactRoot, headRel, body)
		if err == nil && raw != "" {
			s.inventory.installed(workerAbs, nil)
		}
	}
	if err != nil {
		artifactWriteError(w, err)
		return
	}
	s.bytesUploadedIn.Add(n)

	// Announce an uploaded ancestor node by its head-absolute path, the form
	// that Assign hints and the coordinator's index use.
	if closure.IsNodePath(headRel) {
		if hr, ok := readHeadRootsHeader(r); ok && hr.LakeHome != "" {
			s.announce(r.Context(), []string{strings.TrimRight(hr.LakeHome, "/") + "/" + headRel})
		}
	}

	w.WriteHeader(http.StatusNoContent)
}

// badInputEncoding marks a body encoding the worker cannot decode.
type badInputEncoding struct{ error }

// sharedInputPUT installs a verified input for a client that asked to share
// it. The handler decides whether it needs the body before it reads the body
// or creates a decoder: a client that sent Expect: 100-continue then sends no
// body for restored or shared content. The reply names the origin.
func (s *Server) sharedInputPUT(w http.ResponseWriter, r *http.Request, headRel string) {
	source := func(context.Context) (io.Reader, func(), error) {
		body := io.Reader(http.MaxBytesReader(w, r.Body, artifactio.MaxSize))
		release := func() {}
		if hasZstdEncoding(r.Header.Values("Content-Encoding")...) {
			dec, err := zstdpool.GetDecoder(body)
			if err != nil {
				return nil, nil, badInputEncoding{fmt.Errorf("zstd decoder: %w", err)}
			}
			body, release = dec, func() { zstdpool.PutDecoder(dec) }
		}
		if raw := r.Header.Get(artifactio.RawSizeHeader); raw != "" {
			exact, e := artifactio.ExactReader(body, raw)
			if e != nil {
				release()
				return nil, nil, badInputEncoding{e}
			}
			body = exact
		}
		return artifactio.LimitReader(body, artifactio.MaxSize), release, nil
	}
	var n int64
	var err error
	var origin inputOrigin
	if digest := r.Header.Get(inputcache.DigestHeader); digest != "" {
		size, e := strconv.ParseInt(r.Header.Get(inputcache.SizeHeader), 10, 64)
		d := inputcache.Descriptor{Path: headRel, SHA256: digest, Size: size}
		if e != nil || d.Validate() != nil {
			http.Error(w, "invalid input identity", http.StatusBadRequest)
			return
		}
		n, origin, err = s.installInput(r.Context(), d, source)
	} else {
		if r.Header.Get(artifactio.RawSizeHeader) == "" {
			http.Error(w, "missing input size", http.StatusBadRequest)
			return
		}
		var shared bool
		n, shared, err = s.receiveAccepted(r.Context(), filepath.Join(s.cfg.LakeDir, headRel), source)
		origin = originReceived
		if shared {
			origin = originShared
		}
	}
	if err != nil {
		if _, ok := errors.AsType[badInputEncoding](err); ok {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		artifactWriteError(w, err)
		return
	}
	s.bytesUploadedIn.Add(n)
	w.Header().Set(inputcache.OriginHeader, string(origin))
	w.WriteHeader(http.StatusNoContent)
}

// readHeadRootsHeader reads the four head roots from the request headers.
// They are headers because the body of PUT /artifact is the raw file content.
func readHeadRootsHeader(r *http.Request) (*pb.HeadRoots, bool) {
	h := &pb.HeadRoots{
		Workspace:     r.Header.Get("X-Head-Workspace"),
		LakeHome:      r.Header.Get("X-Head-Lake-Dir"),
		Toolchain:     r.Header.Get("X-Head-Toolchain"),
		ToolchainRoot: r.Header.Get("X-Head-Toolchain-Root"),
	}
	return h, h.LakeHome != ""
}

func artifactWriteError(w http.ResponseWriter, err error) {
	var maxBytes *http.MaxBytesError
	if errors.Is(err, artifactio.ErrTooLarge) || errors.As(err, &maxBytes) {
		http.Error(w, "artifact exceeds size limit", http.StatusRequestEntityTooLarge)
		return
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}
