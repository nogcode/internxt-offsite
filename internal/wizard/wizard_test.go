package wizard

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const minimal = `[general]
base_dir = "/srv/internxt-offsite"
drift_roots = ["/srv"]
[proxy]
image = "internxt/webdav:v1.6.10@sha256:<digest>"
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "data"
repo = "main"
paths = ["/srv/data"]
[notify]
type = "none"
`

// lines joins script lines into wizard input, one answer per line.
func lines(l ...string) string { return strings.Join(l, "\n") + "\n" }

var scratch = lines(
	"e", "relative", "/srv/internxt-offsite", "/srv", "", "", "", "internxt/webdav:v1.6.10@sha256:<digest>", "", "", "", "", "", "",
	"r", "a", "Bad_Name", "main", "extra", "", "d", "extra", "q",
	"s", "a", "data", "main", "", "/etc", "/srv/data", "", "", "", "", "", "", "", "", "", "", "q",
	"b", "", "9", "4",
	"n", "2",
	"w",
)

func TestRun(t *testing.T) {
	tests := []struct {
		name     string
		existing string // "" means no file
		input    string
		wantErr  error
		wantOut  []string
		check    func(t *testing.T, c *config.Config)
	}{
		{
			name:    "create from scratch",
			input:   scratch,
			wantOut: []string{"must be an absolute clean path", "proxy.image: must be pinned", "name must match", `repo "main" exists`, `overlaps never-backed-up path "/etc"`, "must be 1..8", "Config written"},
			check: func(t *testing.T, c *config.Config) {
				s := c.Sets[0]
				if s.Name != "data" || s.Repo != "main" || s.Order != 1 || s.Paths[0] != "/srv/data" || s.HookTimeout != config.DefaultHookTimeout {
					t.Errorf("set = %+v", s)
				}
				if len(c.Repos) != 2 || c.Repos["crit"].Remote != "offsite/restic-crit" || c.Notify.Type != "none" || c.Bandwidth.Connections != 4 || len(c.General.DriftRoots) != 1 {
					t.Errorf("config = %+v", c)
				}
			},
		},
		{
			name:     "invalid cron re-prompts",
			existing: minimal,
			input:    lines("c", "every day", "0 5 * * *", "", "", "w"),
			wantOut:  []string{`invalid cron expression "every day"`},
			check: func(t *testing.T, c *config.Config) {
				if c.Schedule.Run != "0 5 * * *" || c.Schedule.Verify != "0 6 * * 0" {
					t.Errorf("schedule = %+v", c.Schedule)
				}
			},
		},
		{
			name:     "edit existing",
			existing: minimal,
			input: lines(
				"s", "e", "1", "", "", "", "", "", "btrfs", "etc/hooks/pre.sh", "", "1h", "x", "10", "", "101", "10", "y", "30", "", "", "", "q",
				"y", "AGE-SECRET-KEY-1X", "age1yubikey1qwerty", "", // gitleaks:allow (fake key: rejection test)
				"n", "1", "",
				"r", "a", "spare", "", "d", "2", "q",
				"w",
			),
			wantOut: []string{`"x" is not a whole number`, "must be 0..100", "not an age recipient"},
			check: func(t *testing.T, c *config.Config) {
				s := c.Sets[0]
				if s.Snapshot != "btrfs" || s.PreHook != "etc/hooks/pre.sh" || s.HookTimeout != config.Duration(time.Hour) ||
					s.Sanity.MinFiles != 10 || s.Sanity.MaxShrinkPct != 10 || s.Retention == nil || s.Retention.Daily != 30 {
					t.Errorf("set = %+v", s)
				}
				if len(c.Escrow.Recipients) != 1 || c.Notify.URLFile != "secrets/hc.url" || len(c.Repos) != 1 {
					t.Errorf("config = %+v", c)
				}
			},
		},
		{
			name:     "negative retention field re-prompts itself",
			existing: minimal + "[retention.default]\nweekly = -1\n",
			input:    lines("e", "", "", "", "", "", "", "", "", "4", "", "", "w"),
			wantOut:  []string{"retention.default.weekly: must be >= 0"},
			check: func(t *testing.T, c *config.Config) {
				if c.Retention.Default != (config.Keep{Daily: 14, Weekly: 4, Monthly: 12, Yearly: 2}) {
					t.Errorf("retention = %+v", c.Retention.Default)
				}
			},
		},
		{
			name:     "numeric repo name is matched by name",
			existing: strings.NewReplacer("[repos.main]", "[repos.a]\nremote = \"offsite/a\"\n[repos.2]", `repo = "main"`, `repo = "2"`).Replace(minimal),
			input:    lines("s", "e", "1", "", "", "", "", "", "", "", "", "", "", "", "", "", "q", "w"),
			check: func(t *testing.T, c *config.Config) {
				if c.Sets[0].Repo != "2" {
					t.Errorf("repo = %q, want 2", c.Sets[0].Repo)
				}
			},
		},
		{
			name:     "invalid config is not written",
			existing: minimal,
			input:    lines("s", "d", "1", "q", "w", "q"),
			wantOut:  []string{"Not written", "at least one [[set]] is required"},
		},
		{
			name:    "EOF writes nothing",
			input:   lines("e", "/srv/internxt-offsite"),
			wantErr: errEOF,
		},
		{
			name:     "EOF keeps existing file",
			existing: minimal,
			input:    lines("c", "0 1 * * *"),
			wantErr:  errEOF,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "etc", "config.toml")
			if tt.existing != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(tt.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out strings.Builder
			err := Run(strings.NewReader(tt.input), &out, path)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("Run() = %v, want %v\n%s", err, tt.wantErr, out.String())
			}
			for _, w := range tt.wantOut {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			data, rerr := os.ReadFile(path)
			if tt.check == nil {
				if tt.existing == "" && rerr == nil || tt.existing != "" && string(data) != tt.existing {
					t.Errorf("config changed:\n%s", data)
				}
				return
			}
			c, err := config.Load(path)
			if err != nil {
				t.Fatalf("written config does not load: %v", err)
			}
			tt.check(t, c)
		})
	}
}

func TestRunBadFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[general\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Run(strings.NewReader(""), &strings.Builder{}, path)
	if exitcode.Code(err) != exitcode.Usage {
		t.Errorf("Run() = %v, want a usage error", err)
	}
}
