package buildrun

import (
	"context"
	"time"

	"golang.org/x/sys/unix"
)

// Linux can assign a new file the previous clock tick's ctime. Wait until
// writes by Lake can no longer share that tick with dependency preparation.
func waitForChangeTime(ctx context.Context, epoch time.Time) error {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		var now unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now); err != nil {
			return err
		}
		if now.Nano() >= epoch.UnixNano() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}
