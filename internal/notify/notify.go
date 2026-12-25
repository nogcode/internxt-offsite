// Package notify tells the monitoring service when a run starts and how it ended.
package notify

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/nogcode/internxt-offsite/internal/config"
)

// The Healthchecks checks. Each has its own ping URL in the secrets file.
const (
	CheckDaily    = "daily"
	CheckVerify   = "verify"
	CheckMonthly  = "monthly"
	CheckTripwire = "tripwire"
	CheckSeed     = "seed"
	// the disk copy's, in a URL file of their own
	CheckDisk     = "disk"
	CheckRotation = "rotation"
)

// The checks each URL file may name; the first one is required.
var (
	checks     = []string{CheckDaily, CheckVerify, CheckMonthly, CheckTripwire, CheckSeed}
	diskChecks = []string{CheckDisk, CheckRotation}
)

// Notifier pings the monitoring service around one run. A returned error is for
// the caller to log; a notifier failure never changes the run's exit code. Pass
// context.WithoutCancel(ctx) to Finish so a SIGTERM still sends the outcome.
type Notifier interface {
	// Start announces that run runID of check has begun.
	Start(ctx context.Context, check, runID string) error
	// Finish reports the outcome: 0 is success, >0 the exit code, <0 a failure without one.
	Finish(ctx context.Context, check, runID string, exitCode int) error
}

// New returns the notifier for n, nil for notify.type = "none"; a healthchecks
// URL file is read from under baseDir.
func New(n config.Notify, baseDir string) (Notifier, error) {
	return newNotifier(n.Type, filepath.Join(baseDir, n.URLFile), checks)
}

// NewDisk returns the disk copy's notifier: alerts.type with urlFile (disk.ping_urls_file),
// which names the checks disk and rotation, or with DiskURLFile; nil without either.
func NewDisk(n config.Notify, urlFile, baseDir string) (Notifier, error) {
	if urlFile == "" {
		urlFile = DiskURLFile
		if _, err := os.Lstat(filepath.Join(baseDir, urlFile)); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // fixed name under base_dir
			return nil, nil
		}
	}
	return newNotifier(n.Type, filepath.Join(baseDir, urlFile), diskChecks)
}

func newNotifier(typ, path string, known []string) (Notifier, error) {
	switch typ {
	case "none":
		return nil, nil
	case "healthchecks":
		h, err := newHealthchecks(path, known)
		if err != nil {
			return nil, err
		}
		return h, nil
	}
	return nil, fmt.Errorf("alerts: unknown type %q", typ)
}
