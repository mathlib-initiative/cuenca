package cacheservice

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/controller"
	"github.com/mathlib-initiative/cuenca/go/internal/objectstore"
)

// BuildRecordPrefix is the private bucket prefix of the controller's build
// records (controller.BuildRecord): BuildRecordPrefix + YYYY/MM/NAME.json.
// No public reader serves it.
const BuildRecordPrefix = "telemetry/builds/v1/"

// buildRecordInterval is the time between two copy passes of build records.
const buildRecordInterval = 30 * time.Second

// BuildRecordUploads lists the build records that the controller has not
// seen copied.
func (c *ControllerClient) BuildRecordUploads(ctx context.Context) ([]controller.BuildRecordUpload, error) {
	data, err := c.do(ctx, "GET", "/v1/build-records", nil, int64(controller.MaxBuildRecordUploads+1)<<20)
	if err != nil {
		return nil, err
	}
	var records []controller.BuildRecordUpload
	if err := json.Unmarshal(data, &records); err != nil || len(records) > controller.MaxBuildRecordUploads {
		return nil, fmt.Errorf("invalid build record list")
	}
	return records, nil
}

// AckBuildRecord confirms the copy of one build record version.
func (c *ControllerClient) AckBuildRecord(ctx context.Context, request, digest string) error {
	_, err := c.do(ctx, "POST", "/v1/build-records/"+request+"/ack", controller.BuildRecordAck{SHA256: digest}, 1<<20)
	return err
}

// copyBuildRecords copies the listed build records to the bucket and
// confirms each. A record whose content does not match its digest or key is
// left for the next pass. The object of a record is replaced by a newer
// version of it.
func (s *Service) copyBuildRecords(ctx context.Context) {
	records, err := s.controller.BuildRecordUploads(ctx)
	if err != nil {
		s.log.Warn("build records unavailable", "error", safeError(err))
		return
	}
	copied := 0
	for _, r := range records {
		if ctx.Err() != nil {
			return
		}
		sum := sha256.Sum256(r.Record)
		if hex.EncodeToString(sum[:]) != r.SHA256 || !controller.ValidBuildRecordKey(r.Key) || !strings.HasSuffix(r.Key, "/"+r.RequestID+".json") {
			s.log.Warn("build record skipped: invalid listing", "request", r.RequestID)
			continue
		}
		if err := s.buildRecordStore.Put(ctx, BuildRecordPrefix+r.Key, r.Record, objectstore.PutOptions{ContentType: "application/json"}); err != nil {
			s.log.Warn("build record copy deferred", "request", r.RequestID, "error", safeError(err))
			continue
		}
		if err := s.controller.AckBuildRecord(ctx, r.RequestID, r.SHA256); err != nil {
			s.log.Warn("build record confirmation deferred", "request", r.RequestID, "error", safeError(err))
			continue
		}
		copied++
	}
	if copied > 0 {
		s.log.Info("build records copied", "count", copied)
	}
}
