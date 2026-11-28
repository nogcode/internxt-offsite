package config

import (
	"testing"
	"time"
)

func TestUploadRate(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 10, 27, h, m, 0, 0, time.Local) }
	day := func(d, h int) time.Time { return time.Date(2026, 10, d, h, 0, 0, 0, time.Local) }
	tests := []struct {
		tt   string
		t    time.Time
		want float64 // -1 means error
	}{
		{"25M", at(12, 0), 25 << 20},
		{"off", at(12, 0), 0},
		{"512", at(12, 0), 512 << 10},
		{"0.5m", at(12, 0), 1 << 19},
		{"100B", at(12, 0), 100},
		{"10M:100k", at(12, 0), 10 << 20},
		{"00:00,25M", at(3, 0), 25 << 20},
		{"08:00,1M 23:00,off", at(8, 0), 1 << 20},
		{"08:00,1M 23:00,off", at(22, 59), 1 << 20},
		{"08:00,1M 23:00,off", at(23, 30), 0},
		{"08:00,1M 23:00,off", at(7, 59), 0}, // before the first entry: yesterday's last one
		{"23:00,2M 08:00,1M", at(9, 0), 1 << 20},
		// 2026-10-27 is a Tuesday; days as rclone reads them
		{"Mon-08:00,1M Sat-00:00,off", at(12, 0), 1 << 20},
		{"Mon-08:00,1M Sat-00:00,off", day(31, 10), 0},
		{"Mon-08:00,1M Sat-00:00,off", day(25, 23), 0},      // Sunday, before the week's first slot: the last one listed
		{"Sat-00:00,off Mon-08:00,1M", day(25, 23), 0},      // entry order does not matter
		{"Sat-23:00,1M Sat-22:00,2M", day(31, 11), 1 << 20}, // rclone v1.76 on a Saturday 11:13 said 1Mi
		{"Sat-22:00,2M Sat-23:00,1M", day(31, 11), 1 << 20},
		{"Mon-08:00,1M Sat-00:00,off", day(26, 7), 0},    // Monday before its slot: Saturday's still holds
		{"08:00,2M tuesday-08:00,1M", at(9, 0), 1 << 20}, // same slot: the later entry wins
		{"tuesday-08:00,1M 08:00,2M", at(9, 0), 2 << 20},
		{"08:00,2M Sat-08:00,off", day(31, 9), 0},
		{"08:00,2M Sat-08:00,off", at(9, 0), 2 << 20},
		{"23:00,2M 08:00,1M", day(25, 7), 2 << 20}, // Sunday 07:00: Saturday 23:00 holds
		{"Xyz-08:00,1M", at(9, 0), -1},
		{"", at(0, 0), -1},
		{"08:00,fast", at(0, 0), -1},
	}
	for _, tc := range tests {
		got, err := UploadRate(tc.tt, tc.t)
		if tc.want < 0 {
			if err == nil {
				t.Errorf("%q: want error, got %v", tc.tt, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q at %s = %v, %v; want %v", tc.tt, tc.t.Format("15:04"), got, err, tc.want)
		}
	}
}
