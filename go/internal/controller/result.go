package controller

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/mathlib-initiative/cuenca/go/internal/buildrun"
	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// BuildResult is the stable public view of a request: the "result" field of
// the status reply (go/docs/REQUEST-API.md). Each key is always
// present; a value that the record does not have is null. A caller reads
// this view and not the "controller" record, whose fields can change.
type BuildResult struct {
	Version   int     `json:"version"`
	RequestID string  `json:"request_id"`
	Project   string  `json:"project"`
	Commit    string  `json:"commit"`
	Patch     bool    `json:"patch"`
	Session   *string `json:"session"`
	State     string  `json:"state"`
	Failure   *string `json:"failure"`
	Reason    *string `json:"reason"`
	Code      *string `json:"code"`
	Toolchain *string `json:"toolchain"`
	Retryable bool    `json:"retryable"`
	// Error describes a failure (resultError): the record's text for a
	// failure of the caller's sources, else a fixed text.
	Error         *string `json:"error"`
	BlockedReason *string `json:"blocked_reason"`
	Attempts      int     `json:"attempts"`
	// Start says how the head workspace of the last attempt started: "live",
	// "snapshot" or "cold"; StartMiss is why a template was not used.
	Start         *string    `json:"start"`
	StartMiss     *string    `json:"start_miss"`
	Workers       *int       `json:"workers"`
	RemoteJobs    *int64     `json:"remote_jobs"`
	Submitted     time.Time  `json:"submitted"`
	Ended         *time.Time `json:"ended"`
	QueuedSeconds *int64     `json:"queued_seconds"`
	BuildSeconds  *int64     `json:"build_seconds"`
	Cache         *string    `json:"cache"`
	// AcceptedArtifacts is the count of artifacts that the accepted map of
	// a published cache names; null for a cache that is not published.
	AcceptedArtifacts *int `json:"accepted_artifacts"`
	// Settled: the request has ended and its cache publication can no
	// longer change.
	Settled bool `json:"settled"`
}

// ResultVersion is the version of BuildResult.
const ResultVersion = 1

// maxResultError bounds BuildResult.Error, in characters.
const maxResultError = 300

// resultOf makes the public view of a record. It reads only the record.
func resultOf(record Record) BuildResult {
	r := record.Request
	v := BuildResult{Version: ResultVersion, RequestID: r.RequestID, Project: r.Project, Commit: r.Commit, Patch: r.Patch != "",
		Session: nullable(r.Session), State: record.State, Failure: nullable(record.Failure), Reason: nullable(record.Reason),
		Code: nullable(record.Code), Toolchain: nullable(record.Toolchain), Retryable: record.Retryable, Error: nullable(resultError(record)), BlockedReason: nullable(record.BlockedReason),
		Attempts: len(record.Attempts), Submitted: record.Submitted, Settled: record.Terminal()}
	if !record.Ended.IsZero() {
		ended := record.Ended
		v.Ended = &ended
	}
	if record.Cache != nil {
		v.Cache = nullable(record.Cache.State)
		if record.Cache.State == "published" && record.Cache.Ack != nil && record.Cache.Ack.AcceptedArtifacts != nil {
			count := *record.Cache.Ack.AcceptedArtifacts
			v.AcceptedArtifacts = &count
		}
		v.Settled = v.Settled && record.Cache.State != "pending"
	}
	if len(record.Attempts) == 0 {
		return v
	}
	if first := record.Attempts[0]; !first.Started.IsZero() && !record.Submitted.IsZero() {
		v.QueuedSeconds = seconds(first.Started.Sub(record.Submitted))
	}
	last := record.Attempts[len(record.Attempts)-1]
	v.Settled = v.Settled && !last.CachePreparationPending && !last.HeadRecoveryRequired
	workers := len(last.Workers)
	v.Workers = &workers
	if !last.Started.IsZero() && !last.Ended.IsZero() {
		v.BuildSeconds = seconds(last.Ended.Sub(last.Started))
	}
	var result struct {
		RemoteJobs    *int64 `json:"remote_jobs"`
		Template      string `json:"template"`
		TemplateMiss  string `json:"template_miss"`
		TemplateStart string `json:"template_start"`
	}
	if len(last.Result) == 0 || json.Unmarshal(last.Result, &result) != nil {
		return v
	}
	v.RemoteJobs, v.StartMiss = result.RemoteJobs, nullable(result.TemplateMiss)
	switch {
	case result.Template == "":
		cold := "cold"
		v.Start = &cold
	case result.TemplateStart == "live" || result.TemplateStart == "snapshot":
		v.Start = nullable(result.TemplateStart)
	}
	return v
}

// The fixed texts of BuildResult.Error, by failure and reason.
var (
	infrastructureErrors = map[string]string{
		buildrun.ReasonLost:        "the build lost a machine that it used",
		buildrun.ReasonExecutor:    "compiler jobs ended with an executor error",
		buildrun.ReasonInterrupted: "the build machine stopped the build",
		buildrun.ReasonSetup:       "the build could not be set up on the build machine",
		buildrun.ReasonKilled:      "a signal ended Lake; the usual cause is the memory limit",
		buildrun.ReasonDeadline:    "the build ran past its deadline",
	}
	failureErrors = map[string]string{
		buildrun.FailureBuild:          "Lake reported errors in the sources; the build log has them",
		buildrun.FailureInfrastructure: "the build infrastructure failed",
		buildrun.FailureOutputs:        "Lake built the targets, but an output that the request asked for was not kept",
		FailurePreparation:             "the service did not prepare the source",
		FailureAuthorization:           "the policy no longer allows this build",
	}
)

// resultError is the public error text of a failed request. Only a source
// failure (the patch or the source does not apply) publishes the record's
// own text, at most maxResultError characters, without control characters.
// Each other failure gets a fixed text: the record's text can hold texts of
// machines and services, also for a build failure, whose compiler errors
// are in the build log. The record keeps its text for operators.
func resultError(record Record) string {
	switch {
	case record.State != StateFailed || record.Failure == "":
		return ""
	case record.Failure == FailurePreparation && record.Reason == preparation.ReasonSource:
		return publicText(record.Error, maxResultError)
	case record.Failure == buildrun.FailureInfrastructure && infrastructureErrors[record.Reason] != "":
		return infrastructureErrors[record.Reason]
	case failureErrors[record.Failure] != "":
		return failureErrors[record.Failure]
	}
	return "the build failed on the service"
}

// nullable is nil for an empty string.
func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// seconds rounds a duration down to whole seconds, and is never negative.
func seconds(d time.Duration) *int64 {
	n := max(int64(d/time.Second), 0)
	return &n
}

// publicText is s as valid UTF-8 with a space for each control character, at
// most limit characters long.
func publicText(s string, limit int) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.ToValidUTF8(s, "") {
		if n == limit {
			break
		}
		if unicode.IsControl(r) {
			r = ' '
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
