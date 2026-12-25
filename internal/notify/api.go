package notify

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/robfig/cron/v3"
)

// KeyFile holds the Healthchecks project API key (read-write) under base_dir;
// setup writes it, and Sync uses it.
const KeyFile = "secrets/hc.key"

// Synced under base_dir records the checks as Sync last set them; without it they are set again.
const Synced = "state/hc-checks.json"

// DiskURLFile under base_dir is the disk copy's URL file when disk.ping_urls_file names none.
const DiskURLFile = "secrets/hc-disk.url"

// shortcut: hosted healthchecks.io only; a self-hosted instance would need this in the config.
var (
	apiURL    = "https://healthchecks.io/api/v3/checks/"
	apiClient = &http.Client{Timeout: 30 * time.Second}
)

const (
	day = 24 * time.Hour
	// SeedGrace is the daily grace while seeding: a run then lasts almost a day.
	SeedGrace = 30 * time.Hour
	// DailyGrace is the daily grace once the seed is uploaded and read back.
	DailyGrace = 6 * time.Hour
)

// Times is a check's period and grace.
type Times struct{ Period, Grace time.Duration }

// defaults fit the default schedule (user guide §6.1).
var defaults = map[string]Times{
	CheckDaily:    {day, SeedGrace},
	CheckSeed:     {day, 4 * day},
	CheckVerify:   {day, 2 * day},
	CheckMonthly:  {7 * day, 7 * day},
	CheckTripwire: {day, 6 * time.Hour},
}

// Wanted returns the checks c needs, with the periods of its schedule and the
// given grace for daily: the disk copy's too when it has a schedule.
func Wanted(c *config.Config, daily time.Duration) map[string]Times {
	want := maps.Clone(defaults)
	set := func(check, expr string) {
		if p := longest(expr); p > 0 {
			want[check] = Times{p, want[check].Grace}
		}
	}
	want[CheckDaily] = Times{day, daily}
	for _, check := range []string{CheckDaily, CheckSeed, CheckTripwire} {
		set(check, c.Schedule.Run)
	}
	set(CheckVerify, c.Schedule.Verify)
	set(CheckMonthly, c.Schedule.Maintenance)
	if c.Disk != nil && c.DiskErr == nil && c.Disk.Schedule != "" {
		want[CheckDisk] = Times{Grace: day} // a first copy and its scrub take most of a day
		set(CheckDisk, c.Disk.Schedule)
		want[CheckRotation] = Times{7 * day, 7 * day}
	}
	return want
}

// longest is the longest time between two slots of a cron expression, 0 when it has none.
func longest(expr string) time.Duration {
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return 0
	}
	var most time.Duration
	last := sched.Next(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) // UTC: no clock changes
	for range 100 {
		next := sched.Next(last)
		most = max(most, next.Sub(last))
		last = next
	}
	return most
}

// CheckName is a check's name and slug in the Healthchecks project.
func CheckName(check string) string { return "ixo-" + check }

// CreateChecks creates the remote copy's checks in the project of key, or
// updates the ones with the same slug (hand-made ones too: same ping URLs),
// and returns the URL file for them.
func CreateChecks(ctx context.Context, key string) ([]byte, error) {
	return create(ctx, key, checks, defaults)
}

// Sync creates or updates the checks want in the project of key, writes the
// URL files that changed under c's base_dir, and records want in Synced.
func Sync(ctx context.Context, key string, c *config.Config, want map[string]Times) error {
	files := map[string][]string{c.Notify.URLFile: checks}
	if _, ok := want[CheckDisk]; ok {
		files[cmp.Or(c.Disk.URLFile, DiskURLFile)] = diskChecks
	}
	for name, names := range files {
		data, err := create(ctx, key, names, want)
		if err != nil {
			return err
		}
		path := filepath.Join(c.General.BaseDir, name)
		if old, err := readURLFile(path); err == nil && bytes.Equal(old, data) {
			continue
		}
		if err := state.WriteFile(path, data); err != nil {
			return err
		}
	}
	return state.Write(filepath.Join(c.General.BaseDir, Synced), want)
}

// create creates or updates the checks names and returns their URL file. Their
// alerts go to every integration of the project.
func create(ctx context.Context, key string, names []string, times map[string]Times) ([]byte, error) {
	var b strings.Builder
	for _, c := range names {
		var res struct {
			PingURL string `json:"ping_url"`
		}
		body := map[string]any{"name": CheckName(c), "slug": CheckName(c), "timeout": secs(times[c].Period), "grace": secs(times[c].Grace), "unique": []string{"slug"}, "channels": "*"}
		if err := callAPI(ctx, key, body, &res); err != nil {
			return nil, fmt.Errorf("healthchecks %s: %w", c, err)
		}
		fmt.Fprintf(&b, "%s %s\n", c, res.PingURL)
	}
	data := []byte(b.String())
	if _, err := parseURLs(data, names); err != nil { // what run will read back
		return nil, fmt.Errorf("healthchecks: %w", err)
	}
	return data, nil
}

func secs(d time.Duration) int64 { return int64(d / time.Second) }

// callAPI posts body to the checks endpoint; matched by "unique", it updates instead of creating.
func callAPI(ctx context.Context, key string, body, res any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", strings.TrimSpace(key))
	req.Header.Set("Content-Type", "application/json")
	resp, err := apiClient.Do(req)
	if err != nil {
		return scrub(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case err != nil:
		return err
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("the API key was refused: create a read-write key in Project Settings › API Access")
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(out, res); err != nil {
		return fmt.Errorf("unexpected answer: %w", err)
	}
	return nil
}
