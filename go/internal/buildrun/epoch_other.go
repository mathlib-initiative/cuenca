//go:build !linux

package buildrun

import (
	"context"
	"time"
)

func waitForChangeTime(context.Context, time.Time) error { return nil }
