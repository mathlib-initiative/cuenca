package controller

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/hostservice"
)

// A transfer stages a snapshot, not an acknowledgment. Status advances
// connectivity only after the local installer has applied the snapshot.
type delivery struct {
	desired *hostservice.Topology
	slots   chan struct{}
	mu      sync.Mutex
	sending bool
	next    time.Time
	delay   time.Duration
}

func (d *delivery) reconcile(client *hostservice.Client, name string, current *hostservice.InstalledTopology) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.desired.Matches(current) {
		d.next, d.delay = time.Time{}, 0
		return
	}
	if d.sending || time.Now().Before(d.next) {
		return
	}
	select {
	case d.slots <- struct{}{}:
	default:
		return
	}
	d.sending = true
	go func() {
		defer func() {
			<-d.slots
			d.mu.Lock()
			defer d.mu.Unlock()
			d.sending = false
			d.delay = min(time.Minute, max(5*time.Second, 2*d.delay))
			d.next = time.Now().Add(d.delay)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := client.PutTopology(ctx, d.desired); err != nil {
			slog.Warn("could not stage topology", "machine", name, "revision", d.desired.Revision, "error", err)
		}
	}()
}
