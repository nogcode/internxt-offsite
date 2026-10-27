package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// UploadRate returns the upload cap in bytes/s that timetable sets at t (local
// clock, as rclone reads it); 0 means unlimited ("off").
func UploadRate(timetable string, t time.Time) (float64, error) {
	if err := checkTimetable(timetable); err != nil {
		return 0, fmt.Errorf("bandwidth.timetable: %w", err)
	}
	rate := timetable
	if strings.Contains(timetable, ",") {
		now := t.Hour()*60 + t.Minute()
		best, last := -1, -1 // latest entry at or before now; else the day's last entry still holds (rclone wraps)
		for e := range strings.FieldsSeq(timetable) {
			hm, r, _ := strings.Cut(e, ",")
			m := atoi(hm[:2])*60 + atoi(hm[3:])
			if m <= now && m > best {
				best, rate = m, r
			}
			if best < 0 && m > last {
				last, rate = m, r
			}
		}
	}
	up, _, _ := strings.Cut(strings.TrimSpace(rate), ":") // up:down
	return parseRate(up)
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
		return 0, fmt.Errorf("bandwidth.timetable: invalid rate %q: %w", r, err)
	}
	return v * mult, nil
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n } // callers pass regexp-checked digits
