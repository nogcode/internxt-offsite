package wizard

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
)

const internxtConf = "[inxt]\ntype = internxt\n"

// loginWiz returns a wizard reading in, on a base_dir with secrets/ and bin/rclone
// holding script (none when ""), and the path of the rclone conf.
func loginWiz(t *testing.T, in io.Reader, out io.Writer, script string) (w *wiz, conf string) {
	t.Helper()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if script != "" {
		writeFile(t, filepath.Join(base, "bin", "rclone"), script, 0o700)
	}
	w = newWiz(in, out)
	w.c = config.Default()
	w.c.General.BaseDir = base
	return w, filepath.Join(base, "secrets", "rclone.conf")
}

func TestLogin(t *testing.T) {
	const (
		lists   = "#!/bin/sh\nexit 0\n" // what Ping runs once logged in
		refuses = "#!/bin/sh\necho 'lsjson: unauthorized (status 401)' >&2\nexit 1\n"
	)
	for _, tt := range []struct {
		name      string
		conf      string      // "": no file, a first login
		mode      os.FileMode // of conf
		rclone    string      // "": not installed
		in        string      // exactly what is asked: a question more or less fails the test
		child     error
		verb      string // of "rclone config"; "": it must not run
		stdin     string
		ok        bool
		namesConf bool // the way out needs the conf's path
	}{
		{
			name: "first login", rclone: lists, in: lines("me@example.com", "hunter2", "123456"),
			verb: "create", stdin: lines("me@example.com", "y", "hunter2", "hunter2", "n", "123456"), ok: true,
		},
		{ // a create would wipe a working [inxt]
			name: "an existing login is renewed", conf: internxtConf, mode: 0o600, rclone: lists, in: lines("123456"),
			verb: "reconnect", stdin: lines("123456"), ok: true,
		},
		{
			name: "first login refused", rclone: lists, in: lines("me@example.com", "hunter2", "123456"),
			child: errors.New("bad password hunter2"),
			verb:  "create", stdin: lines("me@example.com", "y", "hunter2", "hunter2", "n", "123456"),
		},
		{
			name: "renewal refused", conf: internxtConf, mode: 0o600, rclone: lists, in: lines("123456"),
			child: errors.New("bad code 123456"), verb: "reconnect", stdin: lines("123456"), namesConf: true,
		},
		{ // only the code is missing: moving the conf away would not help
			name: "renewal without the 2FA code", conf: internxtConf, mode: 0o600, rclone: lists, in: lines(""),
			child: errors.New("Failed to read line: EOF"), verb: "reconnect", stdin: lines(""),
		},
		{
			name: "rclone exits 0 but the remote refuses", rclone: refuses, in: lines("me@example.com", "hunter2", "123456"),
			verb: "create", stdin: lines("me@example.com", "y", "hunter2", "hunter2", "n", "123456"), namesConf: true,
		},
		{name: "blank password", rclone: lists, in: lines("me@example.com", "")},
		{name: "password not UTF-8", rclone: lists, in: lines("me@example.com", "contrase\xf1a")},
		{name: "password with a space at the end", rclone: lists, in: lines("me@example.com", "hunter2 ")},
		{name: "rclone not installed"},
		{name: "conf others can read", conf: internxtConf, mode: 0o644, rclone: lists, namesConf: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			w, conf := loginWiz(t, strings.NewReader(tt.in), &out, tt.rclone)
			if tt.conf != "" {
				if err := os.WriteFile(conf, []byte(tt.conf), tt.mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(conf, tt.mode); err != nil { // whatever the umask
					t.Fatal(err)
				}
			}
			var verb, stdin string
			w.launch = func(rclone, c, in string, args ...string) error {
				if rclone != filepath.Join(w.c.General.BaseDir, "bin", "rclone") || c != conf {
					t.Errorf("launch(%q, %q)", rclone, c)
				}
				verb, stdin = args[1], in
				if err := os.WriteFile(conf, []byte(internxtConf), 0o600); err != nil { // even when it fails, as rclone does
					t.Error(err)
				}
				return tt.child
			}

			if ok := w.login(); ok != tt.ok {
				t.Errorf("login() = %v, want %v\n%s", ok, tt.ok, out.String())
			}
			if verb != tt.verb || stdin != tt.stdin {
				t.Errorf("rclone config %q, stdin %q; want %q, %q", verb, stdin, tt.verb, tt.stdin)
			}
			if rest, _ := io.ReadAll(w.in); len(rest) > 0 {
				t.Errorf("not asked: %q", rest)
			}
			// a failed first login leaves no conf, or every retry would be a renewal; an existing one stays
			wantConf := tt.conf
			if tt.conf == "" && tt.verb != "" && tt.child == nil {
				wantConf = internxtConf
			}
			if b, _ := os.ReadFile(conf); string(b) != wantConf {
				t.Errorf("conf = %q, want %q", b, wantConf)
			}
			if s := out.String(); strings.Contains(s, "hunter2") || strings.Contains(s, "123456") {
				t.Errorf("a secret reached the screen:\n%s", s)
			}
			if strings.Contains(out.String(), conf) != tt.namesConf {
				t.Errorf("names the conf: want %v:\n%s", tt.namesConf, out.String())
			}
		})
	}
}

// The real launcher, from the menu, on a fake rclone that keeps its argv, env and stdin.
func TestLoginRunsRcloneWithoutLeakingSecrets(t *testing.T) {
	const pass, code = "s3cret pw", "246810" // gitleaks:allow (fake)
	const record = `#!/bin/sh
[ "$1" = lsjson ] && exit 0
echo STDOUT-NOISE
printf STDERR-NOISE >&2
d=${0%/*}
echo "$*" > "$d/argv"
env > "$d/env"
cat > "$d/stdin"
`
	fails := func(stderr string) string { return record + "echo '2026/11/27 10:00:00 " + stderr + "' >&2\nexit 2\n" }
	for _, tt := range []struct{ name, script, shown string }{
		// without --all the real rclone asks none of these questions
		{"ok", record + "case \"$*\" in *--all*) ;; *) exit 9;; esac\numask 077\nprintf '[inxt]\\ntype = internxt\\n' > \"$RCLONE_CONFIG\"\n", ""},
		{"rclone repeats the password", fails("NOTICE: Fatal error: login failed: " + pass + " rejected"), ""},
		{"rclone's last message is shown", fails("NOTICE: Fatal error: login failed: access: Bad 2FA (status 401)"), "access: Bad 2FA (status 401)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("IXO_CALLER_LEAK", "x")
			w, conf := loginWiz(t, nil, nil, tt.script)
			base := w.c.General.BaseDir
			// the real screen: rclone must inherit nothing of it
			tty, err := os.Create(filepath.Join(t.TempDir(), "tty"))
			if err != nil {
				t.Fatal(err)
			}
			stdout, stderr := os.Stdout, os.Stderr
			os.Stdout, os.Stderr = tty, tty
			t.Cleanup(func() { os.Stdout, os.Stderr = stdout, stderr; _ = tty.Close() })

			var out strings.Builder
			path := writeConfig(t, strings.Replace(minimal, "/srv/internxt-offsite", base, 1))
			in := open(internxtLogin) + lines("me@example.com", pass, code) + open(quit)
			if err := Run(strings.NewReader(in), &out, path, Rclone); err != nil {
				t.Fatalf("Run() = %v\n%s", err, out.String())
			}

			read := func(f string) string {
				b, err := os.ReadFile(f)
				if err != nil {
					t.Fatal(err)
				}
				return string(b)
			}
			if got, want := read(filepath.Join(base, "bin", "stdin")), lines("me@example.com", "y", pass, pass, "n", code); got != want {
				t.Errorf("stdin = %q, want %q", got, want)
			}
			env := read(filepath.Join(base, "bin", "env"))
			for where, s := range map[string]string{"argv": read(filepath.Join(base, "bin", "argv")), "environment": env, "screen": out.String()} {
				if strings.Contains(s, pass) || strings.Contains(s, code) {
					t.Errorf("a secret reached the %s:\n%s", where, s)
				}
			}
			if strings.Contains(env, "IXO_CALLER_LEAK") || !strings.Contains(env, "RCLONE_CONFIG="+conf+"\n") {
				t.Errorf("child env:\n%s", env)
			}
			if got := read(tty.Name()); got != "" {
				t.Errorf("rclone reached the terminal: %q", got)
			}
			if !strings.Contains(out.String(), tt.shown) || strings.Contains(out.String(), "NOISE") {
				t.Errorf("want only %q of rclone's output:\n%s", tt.shown, out.String())
			}
			if _, err := os.Stat(conf); (err == nil) != (tt.name == "ok") {
				t.Errorf("conf after the login: %v", err)
			}
		})
	}
}

// Both fakes would end well after 30 s: only the cut makes them fail.
func TestRcloneIsCut(t *testing.T) {
	run := func(t *testing.T, script string) error {
		bin := filepath.Join(t.TempDir(), "rclone")
		writeFile(t, bin, script, 0o700)
		return Rclone(bin, bin+".conf", "")
	}
	t.Run("by its deadline", func(t *testing.T) {
		old := rcloneTimeout
		rcloneTimeout = 100 * time.Millisecond
		t.Cleanup(func() { rcloneTimeout = old })
		if err := run(t, "#!/bin/sh\nexec sleep 30\n"); err == nil {
			t.Error("a hung rclone did not fail")
		}
	})
	// the wizard lives on, so login can remove a half-made conf
	t.Run("by Ctrl-C", func(t *testing.T) {
		if err := run(t, "#!/bin/sh\nkill -INT $PPID\nexec sleep 30\n"); err == nil {
			t.Error("an interrupted rclone did not fail")
		}
	})
}
