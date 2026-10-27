// Package notify tells the monitoring service when a run starts and how it ended.
package notify

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/NGarate/internxt-offsite/internal/config"
)

// The checks of ADR-002 section 10. Each has its own ping URL in the secrets file.
const (
	CheckDaily    = "daily"
	CheckVerify   = "verify"
	CheckMonthly  = "monthly"
	CheckTripwire = "tripwire"
	CheckSeed     = "seed"
)

var checks = []string{CheckDaily, CheckVerify, CheckMonthly, CheckTripwire, CheckSeed}

// Notifier pings the monitoring service around one run. A returned error is for
// the caller to log; a notifier failure never changes the run's exit code. Pass
// context.WithoutCancel(ctx) to Finish so a SIGTERM still sends the outcome.
type Notifier interface {
	// Start announces that run runID of check has begun.
	Start(ctx context.Context, check, runID string) error
	// Finish reports the outcome: 0 is success, >0 the exit code, <0 a failure without one.
	Finish(ctx context.Context, check, runID string, exitCode int) error
}

// None is the notifier for notify.type = "none".
type None struct{}

// Start does nothing.
func (None) Start(context.Context, string, string) error { return nil }

// Finish does nothing.
func (None) Finish(context.Context, string, string, int) error { return nil }

// New returns the notifier for n; a healthchecks URL file is read from under baseDir.
func New(n config.Notify, baseDir string) (Notifier, error) {
	switch n.Type {
	case "none":
		return None{}, nil
	case "healthchecks":
		h, err := NewHealthchecks(filepath.Join(baseDir, n.URLFile))
		if err != nil {
			return nil, err
		}
		return h, nil
	}
	return nil, fmt.Errorf("notify: unknown type %q", n.Type)
}
