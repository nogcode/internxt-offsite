package config

import (
	"fmt"
	"slices"
)

// Verify tunes read-back, the reread and the restore test.
type Verify struct {
	SeedLagWeeks int      `toml:"max_unverified_weeks"`        // alert when a pack stays unverified longer
	SubsetT      int      `toml:"reread_cycle_weeks"`          // parts of the data; each verify reads the next one
	FullRead     []string `toml:"full_reread_repos,omitempty"` // repos every verify checks with --read-data instead
	DrillFiles   int      `toml:"restore_test_files"`          // random files restored per set
	DrillBytes   int64    `toml:"restore_test_max_bytes"`      // cap on their total size per set
}

func defaultVerify() Verify {
	return Verify{SeedLagWeeks: 4, SubsetT: 52, DrillFiles: 20, DrillBytes: 2 << 30}
}

func (v *checker) verify(c *Config) {
	f := c.Verify
	if f.SeedLagWeeks < 1 {
		v.add("verify.max_unverified_weeks", "must be >= 1, got %d", f.SeedLagWeeks)
	}
	if f.SubsetT < 1 || f.SubsetT > 256 {
		v.add("verify.reread_cycle_weeks", "must be 1..256, got %d", f.SubsetT)
	}
	for i, r := range f.FullRead {
		k := fmt.Sprintf("verify.full_reread_repos[%d]", i)
		if _, ok := c.Repos[r]; !ok {
			v.add(k, "unknown repo %q", r)
		} else if slices.Index(f.FullRead, r) != i {
			v.add(k, "duplicate repo %q", r)
		}
	}
	if f.DrillFiles < 1 {
		v.add("verify.restore_test_files", "must be >= 1, got %d", f.DrillFiles)
	}
	if f.DrillBytes < 1 {
		v.add("verify.restore_test_max_bytes", "must be >= 1, got %d", f.DrillBytes)
	}
}
