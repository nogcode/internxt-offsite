package config

import (
	"fmt"
	"slices"
	"strconv"
)

// Verify tunes read-back, the weekly rotation and the drill (ADR-002 §9).
type Verify struct {
	SeedDailyGB  string   `toml:"seed_daily_gb"`       // "auto" (7-day average upload) or GB (1e9 bytes) per day
	SeedLagWeeks int      `toml:"seed_lag_weeks"`      // alert when a pack stays unverified longer
	SubsetT      int      `toml:"subset_t"`            // weekly check reads subset n/T
	FullRead     []string `toml:"full_read,omitempty"` // repos checked with --read-data every week instead
	DrillFiles   int      `toml:"drill_files"`         // random files restored per set
	DrillBytes   int64    `toml:"drill_bytes"`         // cap on their total size per set
}

func defaultVerify() Verify {
	return Verify{SeedDailyGB: "auto", SeedLagWeeks: 4, SubsetT: 52, DrillFiles: 20, DrillBytes: 2 << 30}
}

// SeedDailyBytes returns verify.seed_daily_gb in bytes; 0 means auto.
func (v Verify) SeedDailyBytes() (int64, error) {
	if v.SeedDailyGB == "auto" {
		return 0, nil
	}
	gb, err := strconv.ParseFloat(v.SeedDailyGB, 64)
	if err != nil || !(gb > 0 && gb < 1e9) {
		return 0, fmt.Errorf("must be \"auto\" or a positive number of GB, got %q", v.SeedDailyGB)
	}
	return int64(gb * 1e9), nil
}

func (v *checker) verify(c *Config) {
	f := c.Verify
	if _, err := f.SeedDailyBytes(); err != nil {
		v.add("verify.seed_daily_gb", "%v", err)
	}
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
