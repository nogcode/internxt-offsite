package wizard

import (
	"errors"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const minimal = `[general]
base_dir = "/srv/internxt-offsite"
drift_roots = ["/srv"]
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "data"
repo = "main"
paths = ["/srv/data"]
[notify]
type = "none"
`

const recipients = "[escrow]\nrecipients = [\"age1aaa\", \"age1ccc\"]\n"

// lines joins script lines into wizard input, one answer per line.
func lines(l ...string) string { return strings.Join(l, "\n") + "\n" }

var scratch = lines(
	"e", "relative", "/srv/internxt-offsite", "/srv", "", "", "", "", "", "", "",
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
			wantOut: []string{"must be an absolute clean path", "name must match", `repo "main" exists`, `overlaps never-backed-up path "/etc"`, "must be 1..8", "Config written"},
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
			wantOut: []string{`"x" is not a whole number`, "must be 0..100", "not an age recipient",
				"set (1 data)> ", "notifier (1 healthchecks  2 none) [none]> "},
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
			input:    lines("e", "", "", "", "", "", "", "4", "", "", "w"),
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
			wantOut:  []string{"repo (1 2  2 a) [2]> "},
			check: func(t *testing.T, c *config.Config) {
				if c.Sets[0].Repo != "2" {
					t.Errorf("repo = %q, want 2", c.Sets[0].Repo)
				}
			},
		},
		{
			name:     "blank first list line keeps the list",
			existing: minimal + recipients,
			input:    lines("y", "", "w"),
			wantOut:  []string{"recipient 1 [age1aaa age1ccc]> " + menuPrompt},
			check: func(t *testing.T, c *config.Config) {
				if !slices.Equal(c.Escrow.Recipients, []string{"age1aaa", "age1ccc"}) {
					t.Errorf("recipients = %q", c.Escrow.Recipients)
				}
			},
		},
		{
			name:     "dash on the first list line clears it",
			existing: minimal + recipients,
			input:    lines("y", "-", "w"),
			check: func(t *testing.T, c *config.Config) {
				if c.Escrow.Recipients != nil {
					t.Errorf("recipients = %q", c.Escrow.Recipients)
				}
			},
		},
		{
			name:     "list replaced line by line",
			existing: minimal + recipients,
			input:    lines("y", "age1ddd", "age1eee", "", "w"),
			wantOut:  []string{"recipient 1 [age1aaa age1ccc]> recipient 2> recipient 3> "},
			check: func(t *testing.T, c *config.Config) {
				if !slices.Equal(c.Escrow.Recipients, []string{"age1ddd", "age1eee"}) {
					t.Errorf("recipients = %q", c.Escrow.Recipients)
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

// TestScreen: no banner, no summary, one line per menu.
func TestScreen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := Run(strings.NewReader(lines("x", "s", "q", "y", "", "q")), &out, path, nil); err != nil {
		t.Fatal(err)
	}
	want := menuPrompt + "  choose one of e/r/s/c/b/n/y/l/w/q\n" + menuPrompt +
		"sets: a add  e edit  d delete  q back> " + menuPrompt + "recipient 1> " + menuPrompt
	if out.String() != want {
		t.Errorf("screen:\n%s\nwant:\n%s", out.String(), want)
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

const (
	internxtConf = "[inxt]\ntype = internxt\n"
	menuPrompt   = "e general  r repos  s sets  c schedule  b bandwidth  n notify  y escrow  l login  w write  q quit> "
	createArgs   = "config create inxt internxt --all --no-output"
	// the scripted input is not echoed, so the prompts run together
	asked = "email> password> 2FA code (blank if the account has none)>   logging in...\n"
)

// loginBase makes base with secrets/, bin/rclone holding script (none when ""),
// and etc/config.toml pointing at base; it returns the config path and the conf.
func loginBase(t *testing.T, script string) (path, conf string) {
	t.Helper()
	base := t.TempDir()
	for _, d := range []string{"secrets", "etc"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if script != "" {
		if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte(script), 0o755); err != nil { //nolint:gosec // test executable
			t.Fatal(err)
		}
	}
	path = filepath.Join(base, "etc", "config.toml")
	if err := os.WriteFile(path, []byte(strings.Replace(minimal, "/srv/internxt-offsite", base, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, filepath.Join(base, "secrets", "rclone.conf")
}

// loginScreen is what the wizard printed between choosing l and the next menu.
func loginScreen(out string) string {
	_, s, _ := strings.Cut(out, menuPrompt)
	s, _, _ = strings.Cut(s, menuPrompt)
	return s
}

func TestLogin(t *testing.T) {
	const (
		lsOK   = "#!/bin/sh\n[ \"$1\" = lsjson ] && exit 0\nexit 9\n"
		lsAuth = "#!/bin/sh\necho 'lsjson: unauthorized (status 401)' >&2\nexit 1\n"
		create = "me@example.com\ny\nhunter2\nhunter2\nn\n123456\n"
	)
	tests := []struct {
		name       string
		conf       string // "" means no file
		confMode   os.FileMode
		rclone     string // base/bin/rclone, which Ping runs; "" means not installed
		input      []string
		child      error
		wantArgs   string // "" means the child must not run
		wantStdin  string
		wantScreen string
	}{
		{name: "first login", rclone: lsOK, input: []string{"me@example.com", "hunter2", "123456"},
			wantArgs: createArgs, wantStdin: create, wantScreen: asked + "  login OK\n"},
		{name: "first login without 2FA", rclone: lsOK, input: []string{"me@example.com", "hunter2", ""},
			wantArgs: createArgs, wantStdin: "me@example.com\ny\nhunter2\nhunter2\nn\n\n", wantScreen: asked + "  login OK\n"},
		{name: "reconnect asks only the code", conf: internxtConf, confMode: 0o600, rclone: lsOK, input: []string{"123456"},
			wantArgs: "config reconnect inxt:", wantStdin: "123456\n",
			wantScreen: "2FA code (blank if the account has none)>   logging in...\n  login OK\n"},
		{name: "wrong password", rclone: lsOK, input: []string{"me@example.com", "hunter3", "123456"},
			child:    errors.New("login failed: failed to access: access: Wrong login credentials (status 401)"),
			wantArgs: createArgs, wantStdin: "me@example.com\ny\nhunter3\nhunter3\nn\n123456\n",
			wantScreen: asked + "  login failed: Internxt refused the email, password or 2FA code (failed to access: access: Wrong login credentials (status 401))\n"},
		{name: "2FA code missing", rclone: lsOK, input: []string{"me@example.com", "hunter2", ""},
			child:    errors.New("Failed to read line: EOF"),
			wantArgs: createArgs, wantStdin: "me@example.com\ny\nhunter2\nhunter2\nn\n\n",
			wantScreen: asked + "  login failed: the account has 2FA: choose l again and type the code\n"},
		{name: "no network", rclone: lsOK, input: []string{"me@example.com", "hunter2", "123456"},
			child:    errors.New(`failed to check login requirements: failed to execute login request: Post "https://gateway.internxt.com/drive/auth/login": dial tcp: lookup gateway.internxt.com: no such host`),
			wantArgs: createArgs, wantStdin: create,
			wantScreen: asked + `  login failed: cannot reach Internxt (failed to check login requirements: failed to execute login request: Post "https://gateway.internxt.com/drive/auth/login": dial tcp: lookup gateway.internxt.com: no such host)` + "\n"},
		{name: "rclone's message with the password is not shown", rclone: lsOK, input: []string{"me@example.com", "hunter2", "123456"},
			child: errors.New("bad password hunter2"), wantArgs: createArgs, wantStdin: create,
			wantScreen: asked + "  login failed: rclone's message is not shown because it contains what you typed\n"},
		{name: "rclone's message with the code is not shown", conf: internxtConf, confMode: 0o600, rclone: lsOK, input: []string{"654321"},
			child: errors.New("bad code 654321"), wantArgs: "config reconnect inxt:", wantStdin: "654321\n",
			wantScreen: "2FA code (blank if the account has none)>   logging in...\n  login failed: rclone's message is not shown because it contains what you typed; if the email or password changed, remove <conf> and choose l again\n"},
		{name: "failed reconnect names the way out", conf: internxtConf, confMode: 0o600, rclone: lsOK, input: []string{"654321"},
			child: errors.New("login failed: failed to access: access: Unauthorized (status 401)"), wantArgs: "config reconnect inxt:", wantStdin: "654321\n",
			wantScreen: "2FA code (blank if the account has none)>   logging in...\n  login failed: Internxt refused the email, password or 2FA code (failed to access: access: Unauthorized (status 401)); if the email or password changed, remove <conf> and choose l again\n"},
		{name: "reconnect needs the code", conf: internxtConf, confMode: 0o600, rclone: lsOK, input: []string{""},
			child: errors.New("Failed to read line: EOF"), wantArgs: "config reconnect inxt:", wantStdin: "\n",
			wantScreen: "2FA code (blank if the account has none)>   logging in...\n  login failed: the account has 2FA: choose l again and type the code\n"},
		{name: "blank email asks nothing more", rclone: lsOK, input: []string{""}, wantScreen: "email>   login cancelled\n"},
		{name: "blank password", rclone: lsOK, input: []string{"me@example.com", ""}, wantScreen: "email> password>   login cancelled\n"},
		{name: "password not UTF-8", rclone: lsOK, input: []string{"me@example.com", "contrase\xf1a"}, wantScreen: "email> password>   login not started: the password is not valid UTF-8\n"},
		{name: "password with a space at the end", rclone: lsOK, input: []string{"me@example.com", "hunter2 "},
			wantScreen: "email> password>   login not started: rclone drops spaces at the ends of a password it reads from its input\n"},
		{name: "not installed", input: nil, wantScreen: "  <base>/bin/rclone is missing: run install first\n"},
		{name: "bad conf is left alone", conf: internxtConf, confMode: 0o644, rclone: lsOK,
			wantScreen: "  <conf> must be a regular file with mode 0600 (rclone rewrites its token in it), is -rw-r--r--; login not started (for a new login, move the file away and choose l again)\n"},
		{name: "exit 0 but no login", rclone: lsAuth, input: []string{"me@example.com", "hunter2", "123456"}, wantArgs: createArgs, wantStdin: create,
			wantScreen: asked + `  rclone lsjson: Internxt login failed: run "<base>/bin/rclone config reconnect inxt:" with RCLONE_CONFIG=<conf>: exit status 1` + "\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, conf := loginBase(t, tt.rclone)
			base := filepath.Dir(filepath.Dir(path))
			if tt.conf != "" {
				if err := os.WriteFile(conf, []byte(tt.conf), tt.confMode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(conf, tt.confMode); err != nil {
					t.Fatal(err)
				}
			}
			var gotArgs, gotStdin string
			launch := func(rclone, c, stdin string, args ...string) error {
				if rclone != filepath.Join(base, "bin", "rclone") || c != conf {
					t.Errorf("launch(%q, %q)", rclone, c)
				}
				gotArgs, gotStdin = strings.Join(args, " "), stdin
				if tt.child == nil {
					return os.WriteFile(conf, []byte(internxtConf), 0o600)
				}
				return tt.child
			}
			var out strings.Builder
			// "q" after the login: the wizard stays in the menu whatever the login did
			if err := Run(strings.NewReader(lines(append(append([]string{"l"}, tt.input...), "q")...)), &out, path, launch); err != nil {
				t.Fatalf("Run() = %v\n%s", err, out.String())
			}
			if gotArgs != tt.wantArgs || gotStdin != tt.wantStdin {
				t.Errorf("child got %q stdin %q, want %q stdin %q", gotArgs, gotStdin, tt.wantArgs, tt.wantStdin)
			}
			// a login that fails, or never starts, leaves an existing conf as it was
			if b, _ := os.ReadFile(conf); tt.conf != "" && string(b) != tt.conf {
				t.Errorf("conf = %q, want it untouched", b)
			}
			want := strings.NewReplacer("<conf>", conf, "<base>", base).Replace(tt.wantScreen)
			if got := loginScreen(out.String()); got != want {
				t.Errorf("screen:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// TestLoginRetry: a failed first create leaves a partial [inxt] (rclone saves each
// answer at once); the wizard removes it so the retry is a create again.
func TestLoginRetry(t *testing.T) {
	path, conf := loginBase(t, "#!/bin/sh\nexit 9\n")
	var calls []string
	launch := func(_, c, _ string, args ...string) error {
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
	in := lines("l", "typo@example.com", "pw", "", "l", "me@example.com", "pw", "", "q")
	if err := Run(strings.NewReader(in), &out, path, launch); err != nil {
		t.Fatalf("Run() = %v\n%s", err, out.String())
	}
	if !slices.Equal(calls, []string{createArgs, createArgs}) {
		t.Errorf("calls = %q, want two creates", calls)
	}
	if _, err := os.Stat(conf); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("partial conf not removed: %v", err)
	}
}

// fakeRclone records argv, env and stdin next to itself; "config" then fails
// with stderr when given, else writes a conf; "lsjson" (Ping) succeeds.
func fakeRclone(stderr string) string {
	fail := "umask 077\nprintf '[inxt]\\ntype = internxt\\n' > \"$RCLONE_CONFIG\"\n"
	if stderr != "" {
		fail = "printf 'password:' >&2\necho '" + stderr + "' >&2\nexit 2\n"
	}
	return "#!/bin/sh\n[ \"$1\" = lsjson ] && exit 0\necho 'Choose an alternative below'\nd=${0%/*}\necho \"$*\" > \"$d/argv\"\nenv > \"$d/env\"\ncat > \"$d/stdin\"\n" + fail
}

// TestRclone drives the real launcher through the wizard on a fake rclone that reads its stdin.
func TestRclone(t *testing.T) {
	const pass, code = "s3cret pw", "246810" // gitleaks:allow (fake)
	for _, tt := range []struct{ name, stderr, want string }{
		{name: "ok", want: "  login OK\n"},
		{name: "rclone prints the password", stderr: "2026/11/27 10:00:00 NOTICE: Fatal error: login failed: " + pass + " rejected",
			want: "  login failed: rclone's message is not shown because it contains what you typed\n"},
		{name: "one line from rclone", stderr: "2026/11/27 10:00:00 NOTICE: Fatal error: login failed: failed to access: access: Bad 2FA (status 401)",
			want: "  login failed: Internxt refused the email, password or 2FA code (failed to access: access: Bad 2FA (status 401))\n"},
		{name: "a body that is not JSON", stderr: "2026/11/27 10:00:00 NOTICE: Fatal error: failed to check login requirements: login: <html>\n<body>" + strings.Repeat("x", 300) + "</body>\n</html>\n (status 503)",
			want: "  login failed: cannot reach Internxt (failed to check login requirements: login: <html> <body>" + strings.Repeat("x", 124) + " ... " + strings.Repeat("x", 12) + "</body> </html> (status 503))\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path, _ := loginBase(t, fakeRclone(tt.stderr))
			bin := filepath.Join(filepath.Dir(filepath.Dir(path)), "bin")
			t.Setenv("IXO_CALLER_LEAK", "x")
			// the real screen: rclone inherits nothing of it
			tty, err := os.Create(filepath.Join(t.TempDir(), "tty"))
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := os.Stdout, os.Stderr
			os.Stdout, os.Stderr = tty, tty
			t.Cleanup(func() { os.Stdout, os.Stderr = stdout, stderr; _ = tty.Close() })
			var out strings.Builder
			if err := Run(strings.NewReader(lines("l", "me@example.com", pass, code, "q")), &out, path, Rclone); err != nil {
				t.Fatalf("Run() = %v\n%s", err, out.String())
			}
			if got := loginScreen(out.String()); got != asked+tt.want {
				t.Errorf("screen:\n%s\nwant:\n%s", got, asked+tt.want)
			}
			if b, err := os.ReadFile(tty.Name()); err != nil || len(b) != 0 {
				t.Errorf("rclone reached the terminal: %q, %v", b, err)
			}
			read := func(f string) string {
				b, err := os.ReadFile(filepath.Join(bin, f))
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if got, want := read("stdin"), "me@example.com\ny\n"+pass+"\n"+pass+"\nn\n"+code+"\n"; got != want {
				t.Errorf("stdin = %q, want %q", got, want)
			}
			if got := read("argv"); got != createArgs+"\n" {
				t.Errorf("argv = %q", got)
			}
			env := read("env")
			if strings.Contains(env, pass) || strings.Contains(env, code) {
				t.Error("a secret reached the environment")
			}
			for _, l := range strings.Split(strings.TrimSpace(env), "\n") {
				switch k, _, _ := strings.Cut(l, "="); k {
				case "PATH", "HOME", "RCLONE_CONFIG", "PWD", "SHLVL", "_": // the last three come from sh itself
				default:
					t.Errorf("caller variable leaked: %s", l)
				}
			}
		})
	}
}

func TestRcloneDeadline(t *testing.T) {
	rclone := filepath.Join(t.TempDir(), "rclone")
	if err := os.WriteFile(rclone, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	old := rcloneTimeout
	rcloneTimeout = 100 * time.Millisecond
	t.Cleanup(func() { rcloneTimeout = old })
	start := time.Now()
	err := Rclone(rclone, filepath.Join(t.TempDir(), "rclone.conf"), "x\n", "config", "reconnect", "inxt:")
	if err == nil || err.Error() != "rclone did not finish within 100ms" {
		t.Errorf("Rclone() = %v", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
}

// Ctrl-C during the login must end rclone and return, so login can remove a half-made conf.
func TestRcloneInterrupt(t *testing.T) {
	dir := t.TempDir()
	rclone := filepath.Join(dir, "rclone")
	if err := os.WriteFile(rclone, []byte("#!/bin/sh\n: > \"${0%/*}/up\"\nsleep 30\n"), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt) // the test binary survives its own SIGINT
	t.Cleanup(func() { signal.Stop(sig) })
	go func() {
		for {
			if _, err := os.Stat(filepath.Join(dir, "up")); err == nil {
				_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	err := Rclone(rclone, filepath.Join(dir, "rclone.conf"), "x\n", "config", "reconnect", "inxt:")
	if err == nil || err.Error() != "interrupted" {
		t.Errorf("Rclone() = %v", err)
	}
}
