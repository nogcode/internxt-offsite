package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// KeyFile holds the Healthchecks project API key (read-write) under base_dir;
// setup writes it, and tick uses it once to lower the daily grace after the seed.
const KeyFile = "secrets/hc.key"

// GraceMark under base_dir records that tick lowered the daily grace; creating the checks again removes it.
const GraceMark = "state/hc-grace-lowered"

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

// periods are each check's period and grace (user guide §6.1).
var periods = map[string][2]time.Duration{
	CheckDaily:    {day, SeedGrace},
	CheckSeed:     {day, 4 * day},
	CheckVerify:   {7 * day, 2 * day},
	CheckMonthly:  {31 * day, 7 * day},
	CheckTripwire: {day, 6 * time.Hour},
}

// CheckName is a check's name and slug in the Healthchecks project.
func CheckName(check string) string { return "ixo-" + check }

// CreateChecks creates the checks in the project of key, or updates the ones
// with the same slug (hand-made ones too: same ping URLs), sends their alerts
// to every integration of the project, and returns the URL file for them.
func CreateChecks(ctx context.Context, key string) ([]byte, error) {
	var b strings.Builder
	for _, c := range checks {
		var res struct {
			PingURL string `json:"ping_url"`
		}
		body := map[string]any{"name": CheckName(c), "slug": CheckName(c), "timeout": secs(periods[c][0]), "grace": secs(periods[c][1]), "unique": []string{"slug"}, "channels": "*"}
		if err := callAPI(ctx, key, body, &res); err != nil {
			return nil, fmt.Errorf("healthchecks %s: %w", c, err)
		}
		fmt.Fprintf(&b, "%s %s\n", c, res.PingURL)
	}
	data := []byte(b.String())
	if _, err := parseURLs(data, checks); err != nil { // what run will read back
		return nil, fmt.Errorf("healthchecks: %w", err)
	}
	return data, nil
}

// SetGrace changes the grace of check, found by slug, in the project of key.
func SetGrace(ctx context.Context, key, check string, grace time.Duration) error {
	body := map[string]any{"name": CheckName(check), "slug": CheckName(check), "timeout": secs(periods[check][0]), "grace": secs(grace), "unique": []string{"slug"}}
	if err := callAPI(ctx, key, body, nil); err != nil {
		return fmt.Errorf("healthchecks %s grace: %w", check, err)
	}
	return nil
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
	case res == nil:
		return nil
	}
	if err := json.Unmarshal(out, res); err != nil {
		return fmt.Errorf("unexpected answer: %w", err)
	}
	return nil
}
