package transport

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const secretMarker = "MARKER-not-for-errors"

// newRemote returns a Remote on a temp base_dir whose secrets/rclone.conf (0600) is conf.
func newRemote(t *testing.T, conf string) *Remote {
	t.Helper()
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := NewRemote(&config.Config{General: config.General{BaseDir: base}})
	if err := os.WriteFile(r.Conf, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	return r
}

// fakeRemote points r at testdata/rclone with canned output; it returns the argv/env log path.
func fakeRemote(t *testing.T, out, stderr string, rc int) (*Remote, string) {
	t.Helper()
	t.Setenv("IXO_CALLER_ONLY", "leak") // must not reach the child
	r := newRemote(t, "[inxt]\ntype = internxt\n")
	fake, err := filepath.Abs("testdata/rclone")
	if err != nil {
		t.Fatal(err)
	}
	r.Rclone = fake
	log := filepath.Join(t.TempDir(), "rclone.log")
	r.Env = append(r.Env, "FAKE_RCLONE_LOG="+log, "FAKE_RCLONE_OUT="+out, "FAKE_RCLONE_ERR="+stderr,
		"FAKE_RCLONE_RC="+strconv.Itoa(rc))
	return r, log
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func TestRemoteUsage(t *testing.T) {
	r, log := fakeRemote(t, `{"total":1000,"used":400,"free":600,"trashed":0}`, "", 0)
	u, err := r.Usage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if u != (Usage{Used: 400, Limit: 1000}) {
		t.Errorf("usage %+v", u)
	}
	got := readLog(t, log)
	if !strings.HasPrefix(got, "about --json inxt: --contimeout 30s --timeout 1m --low-level-retries 3\n") {
		t.Errorf("argv: %s", got)
	}
	if !strings.Contains(got, "\nRCLONE_CONFIG="+r.Conf+"\n") || strings.Contains(got, "IXO_CALLER_ONLY") {
		t.Errorf("child env: %s", got)
	}

	for _, out := range []string{`{"used":400}`, `{"total":1000}`, `{"total":0,"used":0}`, `not json`} {
		r, _ := fakeRemote(t, out, "", 0)
		if _, err := r.Usage(context.Background()); err == nil {
			t.Errorf("%s: no error", out)
		}
	}
}

func TestRemotePing(t *testing.T) {
	r, log := fakeRemote(t, `[{"Path":"x"}]`, "", 0)
	if err := r.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, log); !strings.HasPrefix(got, "lsjson --max-depth 1 inxt: --contimeout 30s") {
		t.Errorf("argv: %s", got)
	}

	for _, tt := range []struct{ name, stderr, hint string }{
		{"401", `2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": failed to fetch user info (re-auth failed: re-login fallback failed: re-login check failed: login: Unauthorized (status 401)): failed to fetch user info: refresh token: Unauthorized (status 401)`, "reconnect"},
		{"2FA", `2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)`, "reconnect"},
		{"402", `2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": failed to fetch user info: failed to fetch user info: refresh token: Payment Required (status 402)`, "plan"},
	} {
		r, _ := fakeRemote(t, secretMarker, tt.stderr, 1)
		err := r.Ping(context.Background())
		if exitcode.Code(err) != exitcode.Auth {
			t.Errorf("%s: %v, want Auth", tt.name, err)
			continue
		}
		msg := err.Error()
		reconnect := `rclone lsjson: Internxt login failed: run "` + r.Rclone + ` config reconnect inxt:" with RCLONE_CONFIG=` + r.Conf + ": "
		plan := "rclone lsjson: Internxt refused rclone access (status 402): the plan or account has no rclone access, and a reconnect does not help: "
		want, other := reconnect, plan
		if tt.hint == "plan" {
			want, other = plan, reconnect
		}
		if !strings.HasPrefix(msg, want) || strings.Contains(msg, other) || !strings.Contains(msg, tt.stderr) || strings.Contains(msg, secretMarker) {
			t.Errorf("%s: message %q", tt.name, msg)
		}
	}

	for _, tt := range []struct {
		stderr string
		want   int
	}{
		{`2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": dial tcp 127.0.0.1:443: connect: connection refused`, exitcode.Transport},
		{`2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": refresh token: Service Unavailable (status 503)`, exitcode.Transport},
		{`2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": didn't find section in config file ("inxt")`, exitcode.Fail},
		// a 401 whose re-login then hits the network is still a login problem
		{`2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": failed to fetch user info (re-auth failed: dial tcp 127.0.0.1:443: connect: connection refused): failed to fetch user info: refresh token: Unauthorized (status 401)`, exitcode.Auth},
	} {
		r, _ := fakeRemote(t, secretMarker, tt.stderr, 1)
		err := r.Ping(context.Background())
		if err == nil || exitcode.Code(err) != tt.want || !strings.Contains(err.Error(), tt.stderr) || strings.Contains(err.Error(), secretMarker) {
			t.Errorf("%s: %v, want exit %d with the stderr and without stdout", tt.stderr, err, tt.want)
		}
	}

	// only the stderr tail is kept: rclone's CRITICAL line comes last
	r, _ = fakeRemote(t, "", strings.Repeat("x", 6<<10)+"\nrefresh token: Unauthorized (status 401)", 1)
	if err := r.Ping(context.Background()); exitcode.Code(err) != exitcode.Auth || len(err.Error()) > 5<<10 {
		t.Errorf("6 KiB of stderr: exit %d, want Auth with the tail only", exitcode.Code(err))
	}
}

func TestRemoteDeadline(t *testing.T) {
	r, _ := fakeRemote(t, "", "", 0)
	r.Env = append(r.Env, "FAKE_RCLONE_SLEEP=30")
	r.Timeout = 200 * time.Millisecond
	start := time.Now()
	err := r.Ping(context.Background())
	if exitcode.Code(err) != exitcode.Transport || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("hung rclone: %v, want Transport", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestRemoteCheckConf(t *testing.T) {
	const ok = "# comment\n; other comment\n\n[inxt]\npass = " + secretMarker + "\ntype = internxt\nemail = u@example.com\n"
	for _, tt := range []struct {
		name, conf string
		mode       os.FileMode
		ok         bool
	}{
		{"ok", ok, 0o600, true},
		{"ok after another remote", "[local]\ntype = local\n\n  [ inxt ]  \n  type=internxt  \n", 0o600, true},
		{"missing", "", 0, false},
		{"0644", ok, 0o644, false},
		{"0400", ok, 0o400, false},
		{"no inxt section", "[other]\ntype = webdav\npass = " + secretMarker + "\n", 0o600, false},
		{"webdav", "[inxt]\ntype = webdav\npass = " + secretMarker + "\n", 0o600, false},
		{"type in another section", "[inxt]\npass = " + secretMarker + "\n[other]\ntype = internxt\n", 0o600, false},
	} {
		r := newRemote(t, tt.conf)
		if tt.mode == 0 {
			if err := os.Remove(r.Conf); err != nil {
				t.Fatal(err)
			}
		} else if err := os.Chmod(r.Conf, tt.mode); err != nil {
			t.Fatal(err)
		}
		err := r.CheckConf()
		if (err == nil) != tt.ok {
			t.Errorf("%s: %v, want ok=%v", tt.name, err, tt.ok)
		}
		if err != nil && strings.Contains(err.Error(), secretMarker) {
			t.Errorf("%s: error quotes the conf: %v", tt.name, err)
		}
	}
}
