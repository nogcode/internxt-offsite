// Package config defines, loads, validates and writes the TOML configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/nogcode/internxt-offsite/internal/state"
)

type Config struct {
	General   General         `toml:"general"`
	Repos     map[string]Repo `toml:"repos"`
	Schedule  Schedule        `toml:"schedule"`
	Bandwidth Bandwidth       `toml:"bandwidth"`
	Seed      Seed            `toml:"initial_backup"`
	Retention Retention       `toml:"retention"`
	Sets      []Set           `toml:"set"`
	Notify    Notify          `toml:"alerts"`
	Escrow    Escrow          `toml:"recovery_kit"`
	Verify    Verify          `toml:"verify"`
}

type General struct {
	BaseDir string `toml:"base_dir"`
	// DriftRoots (at least one) are dirs whose top-level entries must each be
	// covered by a set path, a never path or DriftIgnore; others are alerted as drift.
	DriftRoots  []string `toml:"monitored_folders,omitempty"`
	DriftIgnore []string `toml:"unmonitored_paths,omitempty"`
}

type Repo struct {
	Remote string `toml:"remote"`
}

// Schedule holds 5-field cron expressions. Maintenance means the first Sunday:
// cron ORs day-of-month with day-of-week, so tick must add the day <= 7 check.
type Schedule struct {
	Run         string `toml:"backup"`
	Verify      string `toml:"verify"`
	Maintenance string `toml:"maintenance"`
}

type Bandwidth struct {
	Timetable   string `toml:"speed_limits"` // rclone --bwlimit syntax
	Connections int    `toml:"connections"`
}

type Seed struct {
	TrancheTarget Duration `toml:"batch_upload_time"`
}

type Retention struct {
	Default Keep `toml:"default"`
}

// Keep is a restic forget policy.
type Keep struct {
	Daily   int `toml:"daily"`
	Weekly  int `toml:"weekly"`
	Monthly int `toml:"monthly"`
	Yearly  int `toml:"yearly"`
}

type Set struct {
	Name        string   `toml:"name"`
	Repo        string   `toml:"repo"`
	Order       int      `toml:"order"`
	Paths       []string `toml:"paths"`
	ExcludeFile string   `toml:"exclude_file,omitempty"`
	Snapshot    string   `toml:"snapshot,omitempty"`
	PreHook     string   `toml:"pre_hook,omitempty"`
	PostHook    string   `toml:"post_hook,omitempty"`
	HookTimeout Duration `toml:"hook_timeout"`
	Sanity      Sanity   `toml:"expected_size,inline,omitempty"`
	Retention   *Keep    `toml:"retention,inline,omitempty"` // nil: retention.default; replaces it whole
}

type Sanity struct {
	MinFiles     int   `toml:"min_files,omitempty"`
	MinBytes     int64 `toml:"min_bytes,omitempty"`
	MaxShrinkPct int   `toml:"max_shrink_pct,omitempty"`
}

type Notify struct {
	Type    string `toml:"type"` // healthchecks or none
	URLFile string `toml:"ping_urls_file,omitempty"`
	Payload string `toml:"payload,omitempty"` // gone: its one value, "exit-code", is still read and dropped
}

type Escrow struct {
	Recipients []string `toml:"public_keys,omitempty"`
}

// Duration is a time.Duration written as a Go duration string ("20h").
type Duration time.Duration

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	*d = Duration(v)
	return err
}

func (d Duration) MarshalText() ([]byte, error) {
	s := time.Duration(d).String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return []byte(s), nil
}

const DefaultHookTimeout = Duration(30 * time.Minute)

// Default returns a config holding every default; Load decodes over it.
func Default() *Config {
	return &Config{
		Schedule:  Schedule{Run: "30 4 * * *", Verify: "0 6 * * 0", Maintenance: "0 7 * * 0"},
		Bandwidth: Bandwidth{Timetable: "00:00,25M", Connections: 4},
		Seed:      Seed{TrancheTarget: Duration(20 * time.Hour)},
		Retention: Retention{Default: Keep{Daily: 14, Weekly: 4, Monthly: 12, Yearly: 2}},
		Verify:    defaultVerify(),
	}
}

// Load reads, strictly decodes and validates the config at path. On a
// validation error it returns the decoded config too, so the wizard can fix it.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // reading the operator-chosen config is the point
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	data = renameKeys(data)
	c := Default()
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(c); err != nil {
		return nil, decodeError(path, err)
	}
	if c.Notify.Payload == "exit-code" {
		c.Notify.Payload = ""
	}
	lines := keyLines(data)
	for i := range c.Sets {
		// only a missing key gets the default; an explicit "0s" is left for validate
		if _, ok := lines[fmt.Sprintf("set[%d].hook_timeout", i)]; !ok && c.Sets[i].HookTimeout == 0 {
			c.Sets[i].HookTimeout = DefaultHookTimeout
		}
	}
	return c, c.validate(path, lines)
}

var secretKey = regexp.MustCompile(`(?i)pass|secret|token|api_?key|otp|mnemonic`)

func decodeError(path string, err error) error {
	var se *toml.StrictMissingError
	if errors.As(err, &se) {
		var errs []error
		for _, e := range se.Errors {
			row, col := e.Position()
			k := strings.Join(e.Key(), ".")
			msg := "unknown key " + k
			if secretKey.MatchString(e.Key()[len(e.Key())-1]) {
				msg = k + ": inline secret not allowed; store it in a file under secrets/"
			}
			errs = append(errs, fmt.Errorf("%s:%d:%d: %s", path, row, col, redact(msg)))
		}
		return errors.Join(errs...)
	}
	var de *toml.DecodeError
	if errors.As(err, &de) {
		row, col := de.Position()
		return fmt.Errorf("%s:%d:%d: %s", path, row, col, redact(strings.TrimPrefix(de.Error(), "toml: ")))
	}
	return fmt.Errorf("%s: %s", path, redact(err.Error()))
}

// Write stores c at path atomically with mode 0600, creating its directory 0700.
func Write(path string, c *Config) error {
	data, err := toml.Marshal(c)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := state.WriteFile(path, data); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}
