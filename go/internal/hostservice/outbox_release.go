package hostservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/cacheoutbox"
)

// OutboxRelease is the controller's statement that an attempt will not
// publish: the binding of the host's guarded outbox cleanup. The route is
// part of the control API; the role cache does not reach it.
type OutboxRelease struct {
	CacheKey        string `json:"cache_key"`
	AuthoritySHA256 string `json:"authority_sha256"`
	AckSHA256       string `json:"ack_sha256"`
	InstanceID      string `json:"instance_id"`
}

var (
	releaseDigest   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	releaseInstance = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// releaseOutbox runs one bounded cleanup step of an attempt's outbox with
// the controller's binding. A host without an outbox, or whose outbox the
// binding is not about, answers 404.
func (s *Service) releaseOutbox(w http.ResponseWriter, r *http.Request) {
	if s.Publisher == nil || s.Publisher.handle == nil {
		respond(w, nil, os.ErrNotExist)
		return
	}
	var release OutboxRelease
	if err := decode(w, r, &release); err != nil {
		respond(w, nil, err)
		return
	}
	if !releaseDigest.MatchString(release.AuthoritySHA256) || !releaseDigest.MatchString(release.AckSHA256) || !releaseInstance.MatchString(release.InstanceID) {
		http.Error(w, "invalid outbox release", http.StatusBadRequest)
		return
	}
	select {
	case s.Publisher.busy <- struct{}{}:
		defer func() { <-s.Publisher.busy }()
	default:
		w.Header().Set("Retry-After", "1")
		http.Error(w, "outbox operation busy", http.StatusServiceUnavailable)
		return
	}
	body, err := json.Marshal(map[string]any{"operation": cacheoutbox.Cleanup, "cache_key": release.CacheKey,
		"items": map[string]any{r.PathValue("name"): map[string]string{
			"authority_sha256": release.AuthoritySHA256, "ack_sha256": release.AckSHA256, "instance_id": release.InstanceID}}})
	if err != nil {
		respond(w, nil, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), outboxRequestLimit)
	defer cancel()
	output, err := s.Publisher.handle(ctx, cacheoutbox.Cleanup, body)
	if errors.Is(err, cacheoutbox.ErrInvalidRequest) {
		// Another installation's binding, or an invalid one: never this
		// outbox. 404 settles the controller's mark.
		http.Error(w, "no outbox for this release", http.StatusNotFound)
		return
	}
	if err != nil {
		slog.Warn("outbox release failed", "cause", err)
		http.Error(w, "outbox release failed", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(output)
}

// ReleaseOutbox asks the host to release an abandoned attempt's outbox,
// one bounded step. It reports whether the release is complete.
func (c *Client) ReleaseOutbox(ctx context.Context, name string, release OutboxRelease) (bool, error) {
	var answer struct {
		Complete bool   `json:"complete"`
		Blocked  string `json:"blocked"`
	}
	body, err := json.Marshal(release)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	resp, err := c.request(ctx, "POST", "/v1/attempts/"+url.PathEscape(name)+"/outbox-release", strings.NewReader(string(body)))
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return false, fmt.Errorf("invalid outbox release answer")
	}
	return answer.Complete, nil
}
