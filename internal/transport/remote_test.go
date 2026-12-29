package transport

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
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

// fakeRemote points r at testdata/rclone with canned output; it returns the path where that logs its environment.
func fakeRemote(t *testing.T, out, stderr string, rc int) (*Remote, string) {
	t.Helper()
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

func TestUsageReadsRcloneAbout(t *testing.T) {
	for _, tt := range []struct {
		out  string
		want Usage // zero: an error
	}{
		{`{"total":1000,"used":400,"free":600,"trashed":0}`, Usage{Used: 400, Limit: 1000}},
		{`{"used":400}`, Usage{}},
		{`{"total":1000}`, Usage{}},
		{`{"total":0,"used":0}`, Usage{}},
		{`not json`, Usage{}},
	} {
		r, _ := fakeRemote(t, tt.out, "", 0)
		got, err := r.Usage(context.Background())
		if got != tt.want || (err != nil) != (tt.want == Usage{}) {
			t.Errorf("%s: %+v, %v; want %+v", tt.out, got, err, tt.want)
		}
	}
}

func TestRcloneGetsOurConfAndNoCallerVariable(t *testing.T) {
	t.Setenv("IXO_CALLER_ONLY", "leak")
	r, log := fakeRemote(t, "", "", 0)
	if err := r.Ping(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if env := string(b); !strings.Contains(env, "\nRCLONE_CONFIG="+r.Conf+"\n") || strings.Contains(env, "IXO_CALLER_ONLY") {
		t.Errorf("child env:\n%s", env)
	}
}

func TestRcloneFailureIsClassifiedByItsStderr(t *testing.T) {
	const critical = `2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:": `
	for _, tt := range []struct {
		name, stderr string
		want         int
		reconnect    bool // the error says how to log in again: which rclone, with which conf
	}{
		{"401", critical + `failed to fetch user info (re-auth failed: re-login fallback failed: re-login check failed: login: Unauthorized (status 401)): failed to fetch user info: refresh token: Unauthorized (status 401)`, exitcode.Auth, true},
		{"2FA", critical + `failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:)`, exitcode.Auth, true},
		{"402: a reconnect does not help", critical + `failed to fetch user info: failed to fetch user info: refresh token: Payment Required (status 402)`, exitcode.Auth, false},
		{"401 whose new login then hits the network", critical + `failed to fetch user info (re-auth failed: dial tcp 127.0.0.1:443: connect: connection refused): failed to fetch user info: refresh token: Unauthorized (status 401)`, exitcode.Auth, true},
		{"no network", critical + `failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": dial tcp 127.0.0.1:443: connect: connection refused`, exitcode.Transport, false},
		{"503", critical + `refresh token: Service Unavailable (status 503)`, exitcode.Transport, false},
		{"anything else", critical + `didn't find section in config file ("inxt")`, exitcode.Fail, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := fakeRemote(t, secretMarker, tt.stderr, 1)
			err := r.Ping(context.Background())
			if err == nil || exitcode.Code(err) != tt.want {
				t.Fatalf("exit %d (%v), want %d", exitcode.Code(err), err, tt.want)
			}
			msg := err.Error()
			if !strings.Contains(msg, tt.stderr) || strings.Contains(msg, secretMarker) {
				t.Errorf("want rclone's stderr and not its stdout: %q", msg)
			}
			if strings.Contains(msg, r.Rclone) != tt.reconnect || strings.Contains(msg, r.Conf) != tt.reconnect {
				t.Errorf("names rclone and its conf: want %v: %q", tt.reconnect, msg)
			}
		})
	}
}

// rclone's CRITICAL line comes last, so the tail is what classifies it.
func TestLongStderrKeepsOnlyItsTail(t *testing.T) {
	stderr := strings.Repeat("x", 64<<10) + "\nrefresh token: Unauthorized (status 401)"
	r, _ := fakeRemote(t, "", stderr, 1)
	if err := r.Ping(context.Background()); exitcode.Code(err) != exitcode.Auth || len(err.Error()) > len(stderr)/2 {
		t.Errorf("exit %d with %d bytes, want Auth with the tail only", exitcode.Code(err), len(err.Error()))
	}
}

func TestHungRcloneIsCutAsATransportError(t *testing.T) {
	r, _ := fakeRemote(t, "", "", 0)
	r.Env = append(r.Env, "FAKE_RCLONE_SLEEP=30") // then exits 0: only the deadline makes it fail
	r.Timeout = 200 * time.Millisecond
	if err := r.Ping(context.Background()); exitcode.Code(err) != exitcode.Transport || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("hung rclone: %v, want Transport", err)
	}
}

func TestCheckConf(t *testing.T) {
	const ok = "# comment\n; other comment\n\n[inxt]\npass = " + secretMarker + "\ntype = internxt\nemail = u@example.com\n"
	for _, tt := range []struct {
		name, conf string
		mode       os.FileMode // 0: no file
		ok         bool
	}{
		{"ok", ok, 0o600, true},
		{"ok after another remote", "[local]\ntype = local\n\n  [ inxt ]  \n  type=internxt  \n", 0o600, true},
		{"missing", "", 0, false},
		{"0644", ok, 0o644, false},
		{"0400: rclone could not save its token", ok, 0o400, false},
		{"no inxt section", "[other]\ntype = local\npass = " + secretMarker + "\n", 0o600, false},
		{"other type", "[inxt]\ntype = s3\npass = " + secretMarker + "\n", 0o600, false},
		{"type in another section", "[inxt]\npass = " + secretMarker + "\n[other]\ntype = internxt\n", 0o600, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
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
				t.Errorf("%v, want ok=%v", err, tt.ok)
			}
			if err != nil && strings.Contains(err.Error(), secretMarker) {
				t.Errorf("error quotes the conf: %v", err)
			}
		})
	}
}

func TestSizeUsesTheLargestUnitThatFits(t *testing.T) {
	for n, unit := range map[int64]string{1 << 10: " KiB", 1<<40 - 1<<30: " GiB", 1 << 40: " TiB"} {
		if got := Size(n); !strings.HasSuffix(got, unit) {
			t.Errorf("Size(%d) = %q, want%s", n, got, unit)
		}
	}
}
