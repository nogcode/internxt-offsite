package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func TestParseVersion(t *testing.T) {
	for out, want := range map[string]string{
		"restic 0.19.1 compiled with go1.26.4 on linux/amd64\n": "0.19.1",
		"rclone v1.76.0\n- os/version: x\n":                     "1.76.0",
		"":                                                      "",
		"garbage":                                               "",
	} {
		if got := parseVersion(out); got != want {
			t.Errorf("parseVersion(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestBinVersion(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good", "#!/bin/sh\necho 'restic 0.19.1 compiled with go'\n", 0o700)
	old := write("old", "#!/bin/sh\necho 'restic 0.18.0 compiled with go'\n", 0o700)
	noexec := write("noexec", "", 0o600)
	ctx := context.Background()
	if v, err := binVersion(ctx, good, "0.19.1"); err != nil || v != "0.19.1" {
		t.Errorf("good: %q %v", v, err)
	}
	for _, p := range []string{old, noexec, filepath.Join(dir, "missing")} {
		if _, err := binVersion(ctx, p, "0.19.1"); err == nil {
			t.Errorf("%s: no error", p)
		}
	}
}

func TestCheckSecrets(t *testing.T) {
	req := []string{"restic.pw", "extra.key"}
	tests := []struct {
		name     string
		dirMode  os.FileMode
		files    map[string]os.FileMode
		euid     int
		wantErr  string
		wantWarn bool
	}{
		{"ok as non-root warns", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o400}, 1000, "", true},
		{"root enforces owner", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o600}, 0, "want root", false},
		{"loose dir", 0o750, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o600}, 1000, "mode 0700", false},
		{"loose file", 0o700, map[string]os.FileMode{"restic.pw": 0o644, "extra.key": 0o600}, 1000, "restic.pw must be a regular file with mode 0600", true},
		{"missing", 0o700, map[string]os.FileMode{"restic.pw": 0o600}, 1000, "missing extra.key", true},
	}
	for _, tt := range tests {
		if tt.euid == 0 && os.Geteuid() == 0 {
			continue // files would be root-owned; the case needs a non-root owner
		}
		dir := filepath.Join(t.TempDir(), "secrets")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for f, m := range tt.files {
			p := filepath.Join(dir, f)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, m); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(dir, tt.dirMode); err != nil {
			t.Fatal(err)
		}
		warn, err := checkSecrets(dir, req, tt.euid)
		if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.wantErr)
		}
		if (warn != "") != tt.wantWarn {
			t.Errorf("%s: warn = %q", tt.name, warn)
		}
		if err != nil && strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: error spans lines: %q", tt.name, err)
		}
	}
}

func TestRequiredSecrets(t *testing.T) {
	c := &config.Config{Notify: config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}}
	if got := strings.Join(requiredSecrets(c), ","); got != "restic.pw,hc.url" {
		t.Errorf("requiredSecrets = %s", got)
	}
}

func TestChecksReport(t *testing.T) {
	var b bytes.Buffer
	k := &checks{w: &b}
	k.report("a", "fine", nil)
	k.report("b", "", &exitcode.Error{Code: exitcode.Transport, Err: errors.New("down\nstderr tail")})
	k.report("c", "", errors.New("plain"))
	k.note("WARN", "d", "dev")
	want := "OK    a: fine\nFAIL  b: down\nFAIL  c: plain\nWARN  d: dev\n"
	if b.String() != want || k.worst != exitcode.Transport {
		t.Errorf("got %q worst %d", b.String(), k.worst)
	}
}

func TestAborts(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(live)
	cancel()
	tests := []struct {
		ctx  context.Context
		err  error
		want bool
	}{
		{live, errors.New("hook failed"), false},
		{live, &exitcode.Error{Code: exitcode.Partial, Err: errors.New("x")}, false},
		{live, &exitcode.Error{Code: exitcode.Locked, Err: errors.New("x")}, false},
		{live, errors.Join(errors.New("post"), &exitcode.Error{Code: exitcode.Transport, Err: errors.New("x")}), true},
		{live, &exitcode.Error{Code: exitcode.Auth, Err: errors.New("x")}, true},
		{live, fmt.Errorf("restic backup: %w", engine.ErrInterrupted), true},
		{done, errors.New("hook killed"), true},
	}
	for i, tt := range tests {
		if got := aborts(tt.ctx, tt.err); got != tt.want {
			t.Errorf("%d: aborts(%v) = %v", i, tt.err, got)
		}
	}
}

func TestRemoteChecks(t *testing.T) {
	about := `{"total":1099511627776,"used":549755813888,"free":549755813888}`
	tests := []struct {
		name, conf, out, stderr string
		rc                      int
		login                   bool
		worst                   int
		want                    []string
	}{
		{
			"ok", "[inxt]\ntype = internxt\n", about, "", 0, true, exitcode.OK,
			[]string{"OK    rclone conf: mode 0600, [inxt] type = internxt\n", "OK    login: Internxt answers\n", "OK    quota: 512.0 GiB used of 1024.0 GiB (50%)\n"},
		},
		{
			"expired login", "[inxt]\ntype = internxt\n", "", authErr, 1, false, exitcode.Auth,
			[]string{`FAIL  login: rclone lsjson: Internxt login failed: run "`, ` config reconnect inxt:" with RCLONE_CONFIG=`},
		},
		{
			"network down", "[inxt]\ntype = internxt\n", "", transportErr, 1, false, exitcode.Transport,
			[]string{"FAIL  login: rclone lsjson: exit status 1\n"},
		},
		{
			"zero limit", "[inxt]\ntype = internxt\n", `{"total":0,"used":0}`, "", 0, true, exitcode.Fail,
			[]string{"FAIL  quota: rclone about: plan limit is 0 bytes"},
		},
		{
			"not the native remote", "[inxt]\ntype = s3\n", about, "", 0, false, exitcode.Fail,
			[]string{"FAIL  rclone conf: [inxt] in ", "is not type = internxt\nSKIP  login: rclone conf failed\nSKIP  quota: rclone conf failed\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := fakeRemote(t, tt.out, tt.stderr, tt.rc)
			if err := os.MkdirAll(filepath.Dir(r.Conf), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(r.Conf, []byte(tt.conf), 0o600); err != nil {
				t.Fatal(err)
			}
			var b bytes.Buffer
			k := &checks{w: &b}
			if got := remoteChecks(context.Background(), k, r); got != tt.login {
				t.Errorf("login ok = %v", got)
			}
			for _, w := range tt.want {
				if !strings.Contains(b.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, b.String())
				}
			}
			if !tt.login && (strings.Contains(b.String(), "OK    quota") || strings.Contains(b.String(), "FAIL  quota")) {
				t.Errorf("quota probed without a login:\n%s", b.String())
			}
			if k.worst != tt.worst {
				t.Errorf("worst = %d, want %d", k.worst, tt.worst)
			}
		})
	}
}

func TestWorse(t *testing.T) {
	tests := []struct{ a, b, want int }{
		{exitcode.OK, exitcode.Partial, exitcode.Partial},
		{exitcode.Quota, exitcode.Transport, exitcode.Transport}, // the abort must reach tick's retry
		{exitcode.Transport, exitcode.Locked, exitcode.Transport},
		{exitcode.Transport, exitcode.Auth, exitcode.Auth},
		{exitcode.Partial, exitcode.Quota, exitcode.Quota},
	}
	for _, tt := range tests {
		if got := worse(tt.a, tt.b); got != tt.want {
			t.Errorf("worse(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestNotifyChecks(t *testing.T) {
	for _, tt := range []struct {
		name, file string
		mode       os.FileMode
		want       string
	}{
		{
			"two checks, read-only", "daily https://h/d\nseed https://h/s\n", 0o400,
			"OK    alerts: Healthchecks ping_urls_file valid\nWARN  alerts: no ping URL for verify: Healthchecks cannot alert about it\n" +
				"WARN  alerts: no ping URL for monthly: Healthchecks cannot alert about it\nWARN  alerts: no ping URL for tripwire: Healthchecks cannot alert about it\n",
		},
		{"not https", "daily http://h/d\n", 0o600, "FAIL  alerts: ping_urls_file: line 1: daily ping URL must be https, without query or fragment\n"},
		{"loose mode", "daily https://h/d\n", 0o644, "FAIL  alerts: ping_urls_file "},
	} {
		base := t.TempDir()
		if err := os.WriteFile(filepath.Join(base, "hc.url"), []byte(tt.file), tt.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(base, "hc.url"), tt.mode); err != nil { // bypass umask
			t.Fatal(err)
		}
		c := &config.Config{General: config.General{BaseDir: base}, Notify: config.Notify{Type: "healthchecks", URLFile: "hc.url"}}
		var b bytes.Buffer
		k := &checks{w: &b}
		notifyChecks(k, c)
		if !strings.HasPrefix(b.String(), tt.want) || (k.worst != 0) != strings.HasPrefix(tt.want, "FAIL") {
			t.Errorf("%s: worst %d, output:\n%s", tt.name, k.worst, b.String())
		}
	}
	var b bytes.Buffer
	notifyChecks(&checks{w: &b}, &config.Config{Notify: config.Notify{Type: "none"}})
	if b.Len() != 0 {
		t.Errorf("type none: %q", b.String())
	}
}

// doctor on an empty base runs no binary; the notify line proves notifyChecks is wired in.
func TestDoctorReportsNotify(t *testing.T) {
	c := &config.Config{General: config.General{BaseDir: t.TempDir()}, Notify: config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}}
	var b bytes.Buffer
	_ = doctor(context.Background(), c, &b)
	if !strings.Contains(b.String(), "\nFAIL  alerts: ping_urls_file: open ") {
		t.Errorf("no notify line:\n%s", b.String())
	}
	if !strings.Contains(b.String(), "\nWARN  recovery kit: no public keys") {
		t.Errorf("no escrow warning:\n%s", b.String())
	}
	c.Escrow.Recipients = []string{"age1yubikey1x"}
	b.Reset()
	_ = doctor(context.Background(), c, &b)
	if strings.Contains(b.String(), "escrow") {
		t.Errorf("escrow warning with recipients:\n%s", b.String())
	}
}

// doctor runs nothing from a base_dir that fails checkTree.
func TestDoctorUntrustedTree(t *testing.T) {
	base := t.TempDir()
	marker := plantTree(t, base)
	c := &config.Config{General: config.General{BaseDir: base}, Repos: map[string]config.Repo{"main": {}}}
	var b bytes.Buffer
	_ = doctor(context.Background(), c, &b)
	if !strings.Contains(b.String(), "FAIL  base_dir: ") {
		t.Errorf("no base_dir FAIL:\n%s", b.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the untrusted rclone ran:\n%s", b.String())
	}
}

// A remote config error skips the remote checks but not the disk's: no disk
// is a warning, an account that lists nothing and an exclude rsync cannot
// take are failures.
func TestDoctorDisk(t *testing.T) {
	noDisk(t)
	base := t.TempDir()
	for _, d := range []string{"bin", "secrets"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(base, 0o700); err != nil { // checkTree, whatever the umask
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "photos.exclude"), []byte("*.tmp\n**/cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &config.Config{
		General: config.General{BaseDir: base}, RemoteErr: errors.New("repos: bad"), Notify: config.Notify{Type: "healthchecks"},
		Sets: []config.Set{{Name: "photos", Paths: []string{"/srv/photos"}, ExcludeFile: "photos.exclude"}},
		Disk: &config.Disk{Label: "offline", Sets: []string{"photos"}, CloudAccounts: []string{"acct:"}, URLFile: "secrets/hc-disk.url"},
	}
	var b bytes.Buffer
	_ = doctor(context.Background(), c, &b)
	out := b.String()
	for _, want := range []string{
		"FAIL  config: repos: bad\n",
		"OK    disk config: valid, 1 sets, 1 cloud accounts\n",
		"WARN  disk: no disk with the label is connected (label offline): the copy waits until one is plugged in\n",
		"FAIL  cloud account acct:: lists nothing, so the disk copy will not sync it\n",
		"FAIL  disk set photos: photos.exclude line 2: \"**/cache\"",
		"missing rclone-cloud.conf",
		"FAIL  disk alerts: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "login") {
		t.Errorf("remote checks ran with a remote config error:\n%s", out)
	}
}
