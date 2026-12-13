package gocronutils

import (
	"time"

	"github.com/go-co-op/gocron/v2"
)

// NextAlignedStart returns the first UTC interval boundary strictly after now + minPhase.
func NextAlignedStart(now time.Time, interval time.Duration) time.Time {
	earliest := now.UTC().Add(minPhase)
	if interval <= 0 {
		return earliest
	}

	return earliest.Truncate(interval).Add(interval)
}

// WithAlignedStartAt gives replicas the same first run so an advisory lock
// can select one replica to do the work when they fire together.
func WithAlignedStartAt(now time.Time, interval time.Duration) gocron.JobOption {
	return gocron.WithStartAt(gocron.WithStartDateTime(NextAlignedStart(now, interval)))
}
