package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// UploadRate returns the upload cap in bytes/s that timetable sets at t (local
// clock, as rclone reads it); 0 means unlimited ("off"). As rclone does: the
// latest slot at or before t, wrapping round the week (an entry without a day
// is a slot on every day); on the same slot the later entry wins.
func UploadRate(timetable string, t time.Time) (float64, error) {
	if err := checkTimetable(timetable); err != nil {
		return 0, fmt.Errorf("bandwidth.speed_limits: %w", err)
	}
	rate := timetable
	if strings.Contains(timetable, ",") {
		const week = 7 * 24 * 60
		now := (int(t.Weekday())*24+t.Hour())*60 + t.Minute()
		best := -week
		for e := range strings.FieldsSeq(timetable) {
			when, r, _ := strings.Cut(e, ",")
			days := []int{0, 1, 2, 3, 4, 5, 6}
			if d, hm, ok := strings.Cut(when, "-"); ok {
				wd, _ := weekday(d)
				days, when = []int{wd}, hm
			}
			for _, d := range days {
				m := (d*24+atoi(when[:2]))*60 + atoi(when[3:])
				if m > now {
					m -= week // a slot later this week last started a week ago
				}
				if m >= best {
					best, rate = m, r
				}
			}
		}
	}
	up, _, _ := strings.Cut(strings.TrimSpace(rate), ":") // up:down
	return parseRate(up)
}

// weekday parses a day as rclone does: sun..sat or sunday..saturday, any case.
func weekday(s string) (int, bool) {
	for d := time.Sunday; d <= time.Saturday; d++ {
		if n := d.String(); strings.EqualFold(s, n) || strings.EqualFold(s, n[:3]) {
			return int(d), true
		}
	}
	return 0, false
}

// parseRate reads an rclone size: binary multiples, KiB when no suffix.
func parseRate(r string) (float64, error) {
	if strings.EqualFold(r, "off") {
		return 0, nil
	}
	mult := 1024.0
	if i := strings.IndexAny(strings.ToLower(r), "bkmgtp"); i >= 0 {
		mult = math.Pow(1024, float64(strings.IndexByte("bkmgtp", strings.ToLower(r)[i])))
		r = r[:i]
	}
	v, err := strconv.ParseFloat(r, 64)
	if err != nil {
		return 0, fmt.Errorf("bandwidth.speed_limits: invalid rate %q: %w", r, err)
	}
	return v * mult, nil
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n } // callers pass regexp-checked digits
