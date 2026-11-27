package wizard

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/transport"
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
			err := Run(strings.NewReader(tt.input), &out, path, nil)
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
	err := Run(strings.NewReader(""), &strings.Builder{}, path, nil)
	if exitcode.Code(err) != exitcode.Usage {
		t.Errorf("Run() = %v, want a usage error", err)
	}
}

const internxtConf = "[inxt]\ntype = internxt\n"

func TestLogin(t *testing.T) {
	const (
		lsOK   = "#!/bin/sh\n[ \"$1\" = lsjson ] && exit 0\nexit 9\n"
		lsAuth = "#!/bin/sh\necho 'lsjson: unauthorized (status 401)' >&2\nexit 1\n"
		create = "config create inxt internxt --all --no-output"
	)
	tests := []struct {
		name     string
		noRclone bool
		conf     string // "" means no file
		confMode os.FileMode
		rclone   string // base/bin/rclone, which Ping runs
		child    error
		wantArgs string // "" means the child must not run
		wantOut  string
	}{
		{name: "create when no conf", rclone: lsOK, wantArgs: create, wantOut: "  login OK"},
		{name: "reconnect keeps a working conf", conf: internxtConf, confMode: 0o600, rclone: lsOK, wantArgs: "config reconnect inxt:", wantOut: "  login OK"},
		{name: "not installed", noRclone: true, wantOut: "bin/rclone is missing: run install first"},
		{name: "bad conf is left alone", conf: internxtConf, confMode: 0o644, rclone: lsOK, wantOut: "is -rw-r--r--; login not started"},
		{name: "child fails", rclone: lsOK, child: errors.New("exit status 2"), wantArgs: create, wantOut: "  rclone config create: exit status 2"},
		{name: "failed reconnect names the way out", conf: internxtConf, confMode: 0o600, rclone: lsOK, child: errors.New("exit status 1"), wantArgs: "config reconnect inxt:", wantOut: "secrets/rclone.conf and choose l again"},
		{name: "exit 0 but no login", rclone: lsAuth, wantArgs: create, wantOut: `/bin/rclone config reconnect inxt:" with RCLONE_CONFIG=`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			conf := filepath.Join(base, "secrets", "rclone.conf")
			if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
				t.Fatal(err)
			}
			if !tt.noRclone {
				if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte(tt.rclone), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if tt.conf != "" {
				if err := os.WriteFile(conf, []byte(tt.conf), tt.confMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(conf, tt.confMode); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(base, "etc", "config.toml")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(minimal, "/srv/internxt-offsite", base, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			var gotArgs string
			launch := func(rclone, c string, args ...string) error {
				if rclone != filepath.Join(base, "bin", "rclone") || c != conf {
					t.Errorf("launch(%q, %q)", rclone, c)
				}
				gotArgs = strings.Join(args, " ")
				if tt.child == nil {
					return os.WriteFile(conf, []byte(internxtConf), 0o600)
				}
				return tt.child
			}
			var out strings.Builder
			// "q" after "l": the wizard stays in the menu whatever the login did
			if err := Run(strings.NewReader(lines("l", "q")), &out, path, launch); err != nil {
				t.Fatalf("Run() = %v\n%s", err, out.String())
			}
			if gotArgs != tt.wantArgs {
				t.Errorf("child args = %q, want %q", gotArgs, tt.wantArgs)
			}
			if !strings.Contains(out.String(), tt.wantOut) {
				t.Errorf("output lacks %q:\n%s", tt.wantOut, out.String())
			}
		})
	}
}

// TestLoginRetry: a failed first create leaves a partial [inxt] (rclone saves each
// answer at once); the wizard removes it so the retry is a create again.
func TestLoginRetry(t *testing.T) {
	base := t.TempDir()
	conf := filepath.Join(base, "secrets", "rclone.conf")
	for _, d := range []string{"secrets", "bin", "etc"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte("#!/bin/sh\nexit 9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "etc", "config.toml")
	if err := os.WriteFile(path, []byte(strings.Replace(minimal, "/srv/internxt-offsite", base, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	launch := func(_, c string, args ...string) error {
		if _, err := os.Stat(c); err == nil {
			t.Errorf("call %d: conf left from the failed attempt", len(calls))
		}
		calls = append(calls, strings.Join(args, " "))
		if err := os.WriteFile(c, []byte("[inxt]\ntype = internxt\nemail = typo@example.com\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return errors.New("exit status 1")
	}
	var out strings.Builder
	if err := Run(strings.NewReader(lines("l", "l", "q")), &out, path, launch); err != nil {
		t.Fatalf("Run() = %v\n%s", err, out.String())
	}
	const create = "config create inxt internxt --all --no-output"
	if !slices.Equal(calls, []string{create, create}) {
		t.Errorf("calls = %q, want two creates", calls)
	}
	if _, err := os.Stat(conf); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("partial conf not removed: %v", err)
	}
}

// TestTerminal runs the real launcher on a fake rclone that records what it got.
func TestTerminal(t *testing.T) {
	dir := t.TempDir()
	rclone, conf := filepath.Join(dir, "rclone"), filepath.Join(dir, "secrets", "rclone.conf")
	if err := os.Mkdir(filepath.Dir(conf), 0o700); err != nil {
		t.Fatal(err)
	}
	fake := "#!/bin/sh\necho \"$*\" > \"${0%/*}/argv\"\nenv > \"${0%/*}/env\"\nprintf '" + strings.ReplaceAll(internxtConf, "\n", "\\n") + "' > \"$RCLONE_CONFIG\"\n"
	if err := os.WriteFile(rclone, []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IXO_CALLER_LEAK", "x")
	if err := Terminal(rclone, conf, "config", "create", "inxt", "internxt", "--all", "--no-output"); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "argv")); string(b) != "config create inxt internxt --all --no-output\n" {
		t.Errorf("argv = %q", b)
	}
	env, _ := os.ReadFile(filepath.Join(dir, "env"))
	for _, l := range strings.Split(strings.TrimSpace(string(env)), "\n") {
		k, v, _ := strings.Cut(l, "=")
		switch k {
		case "PATH", "HOME", "TERM", "PWD", "SHLVL", "_": // the last three come from sh itself
		case "RCLONE_CONFIG":
			if v != conf {
				t.Errorf("RCLONE_CONFIG = %q", v)
			}
		default:
			t.Errorf("caller variable leaked: %s", l)
		}
	}
	// umask 077 makes the new conf 0600 although the test runs under 022
	if err := (&transport.Remote{Conf: conf, Type: "internxt"}).CheckConf(); err != nil {
		t.Error(err)
	}
}
