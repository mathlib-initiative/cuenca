package hostservice

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestStatusDistinguishesUnknownZeroAndPositiveHeadCapacity(t *testing.T) {
	for _, slots := range []int{-1, 0, 4} {
		t.Run(fmt.Sprint(slots), func(t *testing.T) {
			_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
			if slots >= 0 {
				service.HeadWorkerSlots = &slots
			}
			status, err := service.status()
			if err != nil {
				t.Fatal(err)
			}
			if slots < 0 {
				if status.HeadWorkerSlots != nil {
					t.Fatal("unknown capacity became known")
				}
			} else if status.HeadWorkerSlots == nil || *status.HeadWorkerSlots != slots {
				t.Fatalf("capacity not advertised: %+v", status)
			}
		})
	}
}

func TestHostRejectsNegativeAdvertisedHeadCapacity(t *testing.T) {
	_, _, service := host(t, filepath.Join(t.TempDir(), "toolchain"), environment)
	negative := -1
	service.HeadWorkerSlots = &negative
	if _, err := service.Handler(); err == nil {
		t.Fatal("negative advertised capacity accepted")
	}
}
