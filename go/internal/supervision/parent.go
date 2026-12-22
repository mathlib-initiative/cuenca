// Package supervision implements the worker's lifetime link to its host agent.
package supervision

import (
	"context"
	"io"
)

// Watch cancels execution when the parent closes its lifetime pipe. The pipe
// is absent from child ExtraFiles, so a compiler cannot keep it open.
func Watch(input io.Reader, cancel context.CancelFunc) {
	_, _ = io.Copy(io.Discard, input)
	cancel()
}
