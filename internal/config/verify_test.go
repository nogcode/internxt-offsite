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
		{"zero lag", func(v *Verify) { v.SeedLagWeeks = 0 }, "verify.max_unverified_weeks"},
		{"T 1", func(v *Verify) { v.SubsetT = 1 }, ""},
		{"T 256", func(v *Verify) { v.SubsetT = 256 }, ""},
		{"T 0", func(v *Verify) { v.SubsetT = 0 }, "verify.reread_cycle_weeks: must be 1..256"},
		{"T 257", func(v *Verify) { v.SubsetT = 257 }, "verify.reread_cycle_weeks: must be 1..256"},
		{"full read", func(v *Verify) { v.FullRead = []string{"crit"} }, ""},
		{"full read unknown", func(v *Verify) { v.FullRead = []string{"x"} }, `verify.full_reread_repos[0]: unknown repo "x"`},
		{"full read duplicate", func(v *Verify) { v.FullRead = []string{"crit", "crit"} }, "verify.full_reread_repos[1]: duplicate"},
		{"zero drill files", func(v *Verify) { v.DrillFiles = 0 }, "verify.restore_test_files"},
		{"zero drill bytes", func(v *Verify) { v.DrillBytes = 0 }, "verify.restore_test_max_bytes"},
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

func TestLoadVerify(t *testing.T) {
	c, err := Load(write(t, valid+"\n[verify]\nseed_lag_weeks = 6\nsubset_t = 104\nfull_read = [\"crit\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := defaultVerify()
	want.SeedLagWeeks, want.SubsetT, want.FullRead = 6, 104, []string{"crit"}
	if !reflect.DeepEqual(c.Verify, want) {
		t.Errorf("verify = %+v, want %+v", c.Verify, want)
	}
}
