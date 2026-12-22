package hostservice

import (
	"context"
	"io"
	"net/url"

	"github.com/mathlib-initiative/cuenca/go/internal/preparation"
)

// maxPreparationAnswerBytes bounds an answer about a preparation, whose result
// carries a bounded diagnostic and the dependency list.
const maxPreparationAnswerBytes = 6*preparation.MaxResultBytes + maxAnswerBytes

// StartPreparation asks the host to prepare the pinned source of one project
// commit. The same spec again changes nothing and answers the current status.
func (c *Client) StartPreparation(ctx context.Context, spec preparation.Spec) (v preparation.Status, err error) {
	err = c.callLimit(ctx, "PUT", "/v1/preparations/"+url.PathEscape(spec.Name), spec, &v, maxPreparationAnswerBytes)
	return
}

// Preparation reports a preparation; an ended one carries its result.
func (c *Client) Preparation(ctx context.Context, name string) (v preparation.Status, err error) {
	err = c.callLimit(ctx, "GET", "/v1/preparations/"+url.PathEscape(name), nil, &v, maxPreparationAnswerBytes)
	return
}

// CancelPreparation asks a preparation to stop.
func (c *Client) CancelPreparation(ctx context.Context, name string) (v preparation.Status, err error) {
	err = c.callLimit(ctx, "POST", "/v1/preparations/"+url.PathEscape(name)+"/cancel", nil, &v, maxPreparationAnswerBytes)
	return
}

// PreparationLog copies the bounded sandbox log of a preparation.
func (c *Client) PreparationLog(ctx context.Context, name string, out io.Writer) error {
	r, err := c.request(ctx, "GET", "/v1/preparations/"+url.PathEscape(name)+"/log", nil)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	_, err = io.Copy(out, io.LimitReader(r.Body, preparation.MaxLogBytes))
	return err
}

// ReleasePreparation releases an ended preparation and its source reference.
func (c *Client) ReleasePreparation(ctx context.Context, name string) error {
	r, err := c.request(ctx, "DELETE", "/v1/preparations/"+url.PathEscape(name), nil)
	if err == nil {
		r.Body.Close()
	}
	return err
}
