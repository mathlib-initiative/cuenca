package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/prep"
)

// A patch build sends the local changes of a checkout as a patch object
// (prep.LocalPatch) against a base commit that the service can fetch. The
// checkout's top level is the project root.

// newRequestID names a request of op: "patch-" for submit-patch, "build-"
// for submit, then the time and a random suffix.
func newRequestID(op string, now time.Time) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	prefix := "build-"
	if op == "submit-patch" {
		prefix = "patch-"
	}
	return prefix + now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// submitPatch sends the request and its patch object as one multipart
// submission: the request part, then the patch part. A retry sends the
// same bytes.
func (c *cli) submitPatch(ctx context.Context, a *api, request map[string]any, object []byte) ([]byte, error) {
	value, err := canonical(request)
	if err != nil {
		return nil, fail("invalid request")
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="request"`)
	header.Set("Content-Type", "application/json")
	part, err := form.CreatePart(header)
	if err == nil {
		_, err = part.Write(value)
	}
	if err == nil {
		header = textproto.MIMEHeader{}
		header.Set("Content-Disposition", `form-data; name="patch"; filename="patch.tar.zst"`)
		header.Set("Content-Type", "application/zstd")
		part, err = form.CreatePart(header)
	}
	if err == nil {
		_, err = part.Write(object)
	}
	if err == nil {
		err = form.Close()
	}
	if err != nil {
		return nil, fail("invalid request")
	}
	return a.post(ctx, buildsPath, body.Bytes(), form.FormDataContentType())
}

// buildPatch submits the local changes of the checkout at o.repo and, with
// o.follow, follows the build. A checkout without changes builds its base in
// a session; without a session it is a commit build, which "submit" sends.
func (c *cli) buildPatch(ctx context.Context, a *api, o *options) (int, error) {
	top, base, err := prep.LocalBase(ctx, o.repo, o.base, o.remote)
	if err != nil {
		return exitRefused, fail(err.Error())
	}
	if !commitPattern.MatchString(base) {
		return exitRefused, fail("the base must be a full SHA-1 commit")
	}
	object, p, err := prep.LocalPatch(ctx, top, base)
	empty := errors.Is(err, prep.ErrNoChanges)
	switch {
	case empty && o.session == "":
		return exitRefused, failNext(exitRefused, "the checkout has no changes against the base "+base,
			command(c.origin, "submit", o.project, base))
	case err != nil && !empty:
		return exitRefused, fail(err.Error())
	}
	request := map[string]any{"request_id": o.requestID, "project": o.project, "commit": base, "targets": o.targets}
	if o.warnings {
		request["warnings_as_errors"] = true
	}
	if o.clean {
		request["clean_project"] = true
	}
	if o.session != "" {
		// A new edit makes the session's build that runs obsolete.
		request["session"], request["supersede"] = o.session, true
	}
	fmt.Fprintln(c.env.stderr, "request_id="+o.requestID)
	if empty {
		fmt.Fprintf(c.env.stderr, "request %s: base %s, no local changes\n", o.requestID, base)
		return c.submitted(ctx, a, o, func() ([]byte, error) { return a.call(ctx, "POST", buildsPath, request) })
	}
	sum := sha256.Sum256(object)
	request["patch"] = hex.EncodeToString(sum[:])
	fmt.Fprintf(c.env.stderr, "request %s: base %s, %d changed and %d deleted files, %d bytes\n", o.requestID, base, len(p.Files), len(p.Deleted), len(object))
	return c.submitted(ctx, a, o, func() ([]byte, error) { return c.submitPatch(ctx, a, request, object) })
}
