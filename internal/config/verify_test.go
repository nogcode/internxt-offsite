package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateVerify(t *testing.T) {
	tests := []struct {
		name string
		edit func(v *Verify)
		want string // substring of the error; "" means valid
	}{
		{"defaults", func(*Verify) {}, ""},
		{"fixed budget", func(v *Verify) { v.SeedDailyGB = "50.5" }, ""},
		{"bad budget", func(v *Verify) { v.SeedDailyGB = "lots" }, "verify.seed_daily_gb: must be"},
		{"zero budget", func(v *Verify) { v.SeedDailyGB = "0" }, "verify.seed_daily_gb: must be"},
		{"negative budget", func(v *Verify) { v.SeedDailyGB = "-1" }, "verify.seed_daily_gb: must be"},
		{"NaN budget", func(v *Verify) { v.SeedDailyGB = "NaN" }, "verify.seed_daily_gb: must be"},
		{"zero lag", func(v *Verify) { v.SeedLagWeeks = 0 }, "verify.seed_lag_weeks"},
		{"T 1", func(v *Verify) { v.SubsetT = 1 }, ""},
		{"T 256", func(v *Verify) { v.SubsetT = 256 }, ""},
		{"T 0", func(v *Verify) { v.SubsetT = 0 }, "verify.subset_t: must be 1..256"},
		{"T 257", func(v *Verify) { v.SubsetT = 257 }, "verify.subset_t: must be 1..256"},
		{"full read", func(v *Verify) { v.FullRead = []string{"crit"} }, ""},
		{"full read unknown", func(v *Verify) { v.FullRead = []string{"x"} }, `verify.full_read[0]: unknown repo "x"`},
		{"full read duplicate", func(v *Verify) { v.FullRead = []string{"crit", "crit"} }, "verify.full_read[1]: duplicate"},
		{"zero drill files", func(v *Verify) { v.DrillFiles = 0 }, "verify.drill_files"},
		{"zero drill bytes", func(v *Verify) { v.DrillBytes = 0 }, "verify.drill_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.edit(&c.Verify)
			err := c.Validate()
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("Validate = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestSeedDailyBytes(t *testing.T) {
	for in, want := range map[string]int64{"auto": 0, "1": 1e9, "0.5": 5e8, "120": 120e9} {
		if got, err := (Verify{SeedDailyGB: in}).SeedDailyBytes(); err != nil || got != want {
			t.Errorf("%q -> %d, %v; want %d", in, got, err, want)
		}
	}
}

func TestLoadVerify(t *testing.T) {
	c, err := Load(write(t, valid+"\n[verify]\nseed_daily_gb = \"40\"\nsubset_t = 104\nfull_read = [\"crit\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := defaultVerify()
	want.SeedDailyGB, want.SubsetT, want.FullRead = "40", 104, []string{"crit"}
	if !reflect.DeepEqual(c.Verify, want) {
		t.Errorf("verify = %+v, want %+v", c.Verify, want)
	}
}
