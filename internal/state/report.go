package state

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// reportsKept is how many run reports stay on disk; the oldest go on each write.
// shortcut: count-based rotation, not age-based, so the history depth varies with the run rate; switch to age if a fixed period must be covered.
const reportsKept = 200

var actionRE = regexp.MustCompile(`^[a-z-]+$`)

// ReportDir returns the run report directory for base_dir.
func ReportDir(baseDir string) string { return filepath.Join(baseDir, "logs", "runs") }

// Report is one action's local record. It names sets and carries error text,
// so it never leaves the NAS.
type Report struct {
	Action   string        `json:"action"` // run, tick, verify, forget, prune, drill
	Start    time.Time     `json:"start"`
	End      time.Time     `json:"end"`
	ExitCode int           `json:"exit_code"`
	Error    string        `json:"error,omitempty"`
	Sets     []SetReport   `json:"sets,omitempty"`
	Quota    *Quota        `json:"quota,omitempty"`    // nil: not probed
	Verify   *VerifyReport `json:"verify,omitempty"`   // nil: no verification ran
	Tripwire []string      `json:"tripwire,omitempty"` // block reasons; empty when no block
	HTTP     *HTTPCounts   `json:"http,omitempty"`     // nil: the proxy log had no lines for the window
}

// SetReport is one set's outcome in a run.
type SetReport struct {
	Name      string  `json:"name"`
	Status    string  `json:"status"` // ok, fail or skip
	Seed      *Seed   `json:"seed,omitempty"`
	DataAdded int64   `json:"data_added_bytes"` // restic data_added_packed
	Files     int64   `json:"files"`            // restic total_files_processed
	Seconds   float64 `json:"seconds"`
	Error     string  `json:"error,omitempty"`
}

// Seed is a set's seed progress: tranche K of N.
type Seed struct {
	K int `json:"k"`
	N int `json:"n"`
}

// Quota is the account usage in bytes.
type Quota struct {
	Used  int64 `json:"used_bytes"`
	Limit int64 `json:"limit_bytes"`
}

// VerifyReport is the verification coverage of a run.
type VerifyReport struct {
	ReadBack   int `json:"read_back_packs"`
	Mismatches int `json:"mismatches"`
	Unverified int `json:"unverified_packs"` // still waiting for read-back
	Subset     int `json:"subset_n"`         // n of n/T; 0 when no read-data subset ran
	Subsets    int `json:"subset_t"`         // T
}

// HTTPCounts are throttle and outage responses from the proxy log for the run's window.
type HTTPCounts struct {
	Throttled   int `json:"http_429"`
	Banned      int `json:"http_1015"`
	Unavailable int `json:"http_503"`
}

// WriteReport stores r as logs/runs/<start>-<action>.json (0600) and then
// deletes the oldest reports beyond reportsKept. A rotation error comes back
// with the path of the report, which was written.
func WriteReport(baseDir string, r *Report) (string, error) {
	if !actionRE.MatchString(r.Action) {
		return "", fmt.Errorf("write report: invalid action %q", r.Action)
	}
	dir := ReportDir(baseDir)
	// the UTC timestamp has a fixed width, so names sort in time order
	path := filepath.Join(dir, r.Start.UTC().Format("20060102T150405.000000000Z")+"-"+r.Action+".json")
	if err := Write(path, r); err != nil {
		return "", fmt.Errorf("write report: %w", err)
	}
	return path, rotate(dir, reportsKept)
}

// rotate deletes the oldest JSON files in dir so that at most keep remain.
func rotate(dir string, keep int) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("rotate reports: %w", err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	for _, n := range names[:max(0, len(names)-keep)] {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			return fmt.Errorf("rotate reports: %w", err)
		}
	}
	return nil
}
