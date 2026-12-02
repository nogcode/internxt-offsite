package config

import (
	"fmt"
	"slices"
)

// Verify tunes read-back, the weekly rotation and the drill.
type Verify struct {
	SeedLagWeeks int      `toml:"seed_lag_weeks"`      // alert when a pack stays unverified longer
	SubsetT      int      `toml:"subset_t"`            // weekly check reads subset n/T
	FullRead     []string `toml:"full_read,omitempty"` // repos checked with --read-data every week instead
	DrillFiles   int      `toml:"drill_files"`         // random files restored per set
	DrillBytes   int64    `toml:"drill_bytes"`         // cap on their total size per set
}

func defaultVerify() Verify {
	return Verify{SeedLagWeeks: 4, SubsetT: 52, DrillFiles: 20, DrillBytes: 2 << 30}
}

func (v *checker) verify(c *Config) {
	f := c.Verify
	if f.SeedLagWeeks < 1 {
		v.add("verify.seed_lag_weeks", "must be >= 1, got %d", f.SeedLagWeeks)
	}
	if f.SubsetT < 1 || f.SubsetT > 256 {
		v.add("verify.subset_t", "must be 1..256, got %d", f.SubsetT)
	}
	for i, r := range f.FullRead {
		k := fmt.Sprintf("verify.full_read[%d]", i)
		if _, ok := c.Repos[r]; !ok {
			v.add(k, "unknown repo %q", r)
		} else if slices.Index(f.FullRead, r) != i {
			v.add(k, "duplicate repo %q", r)
		}
	}
	if f.DrillFiles < 1 {
		v.add("verify.drill_files", "must be >= 1, got %d", f.DrillFiles)
	}
	if f.DrillBytes < 1 {
		v.add("verify.drill_bytes", "must be >= 1, got %d", f.DrillBytes)
	}
}
