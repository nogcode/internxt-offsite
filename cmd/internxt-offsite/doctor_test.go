package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func TestBinVersion(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		name, body string
		ok         bool
	}{
		{"restic", "echo 'restic 1.2.3 compiled with go1.26.4 on linux/amd64'", true},
		{"rclone", "echo 'rclone v1.2.3\n- os/version: x'", true},
		{"old", "echo 'restic 1.2.2 compiled with go'", false},
		{"garbage", "echo garbage", false},
		{"silent", ":", false},
		{"failing", "echo 'restic 1.2.3'; exit 1", false},
	} {
		script(t, dir, tt.name, tt.body)
		if v, err := binVersion(context.Background(), filepath.Join(dir, tt.name), "1.2.3"); (err == nil) != tt.ok || tt.ok && v != "1.2.3" {
			t.Errorf("%s: %q, %v", tt.name, v, err)
		}
	}
	if _, err := binVersion(context.Background(), filepath.Join(dir, "missing"), "1.2.3"); err == nil {
		t.Error("a missing binary passed")
	}
}

// secretsDir writes files, each with its mode, in a new secrets dir.
func secretsDir(t *testing.T, files map[string]os.FileMode) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "secrets")
	mustDo(t, os.Mkdir(dir, 0o700))
	for f, m := range files {
		mustDo(t, os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600))
		mustDo(t, os.Chmod(filepath.Join(dir, f), m)) // bypass umask
	}
	return dir
}

func TestCheckSecretsModes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		dirMode os.FileMode
		files   map[string]os.FileMode
		wantErr bool
	}{
		{"private", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o400}, false},
		{"loose dir", 0o750, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o600}, true},
		{"loose file", 0o700, map[string]os.FileMode{"restic.pw": 0o644, "extra.key": 0o600}, true},
		{"loose file nobody asked for", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "extra.key": 0o600, "old.key": 0o640}, true},
		{"missing file", 0o700, map[string]os.FileMode{"restic.pw": 0o600}, true},
	} {
		dir := secretsDir(t, tt.files)
		mustDo(t, os.Chmod(dir, tt.dirMode))
		if _, err := checkSecrets(dir, []string{"restic.pw", "extra.key"}, 1000); (err != nil) != tt.wantErr {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func TestCheckSecretsOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs files not owned by root")
	}
	dir := secretsDir(t, map[string]os.FileMode{"restic.pw": 0o600})
	if _, err := checkSecrets(dir, nil, 0); err == nil {
		t.Error("root accepts secrets of another user")
	}
	if warn, err := checkSecrets(dir, nil, 1000); err != nil || warn == "" {
		t.Errorf("not root: warn %q, err %v; want only a warning", warn, err)
	}
}

func TestWorstExitCodeIsKept(t *testing.T) {
	for _, tt := range []struct{ a, b, want int }{
		{exitcode.OK, exitcode.Partial, exitcode.Partial},
		{exitcode.Quota, exitcode.Transport, exitcode.Transport}, // the abort must reach tick's retry
		{exitcode.Transport, exitcode.Locked, exitcode.Transport},
		{exitcode.Transport, exitcode.Auth, exitcode.Auth},
		{exitcode.Partial, exitcode.Quota, exitcode.Quota},
	} {
		k := &checks{w: io.Discard}
		k.report("", "", &exitcode.Error{Code: tt.a, Err: errors.New("a")})
		k.report("", "", &exitcode.Error{Code: tt.b, Err: errors.New("b")})
		k.report("", "", nil)
		if k.worst != tt.want {
			t.Errorf("%d then %d: %d, want %d", tt.a, tt.b, k.worst, tt.want)
		}
	}
}

// readyConfig is a config with both copies on a base_dir where doctor finds
// nothing wrong. The restic and rclone of its bin/ log their arguments to the returned file.
func readyConfig(t *testing.T) (c *config.Config, ranLog string) {
	t.Helper()
	c = testConfig(t, "photos")
	base, tools := c.General.BaseDir, t.TempDir()
	ranLog = filepath.Join(t.TempDir(), "ran")
	mustDo(t, os.Chmod(base, 0o700)) // checkTree, whatever the umask
	for _, d := range []string{"secrets", "cache", "tmp"} {
		mustDo(t, os.Mkdir(filepath.Join(base, d), 0o700))
	}
	for f, body := range map[string]string{
		"secrets/restic.pw": "x", "secrets/rclone.conf": "[inxt]\ntype = internxt\n", "secrets/rclone-cloud.conf": "",
		"secrets/hc.url": "daily https://h/d-secret\n", "secrets/hc-disk.url": "disk https://h/k-secret\n", "photos.exclude": "*.tmp\n",
	} {
		mustDo(t, os.WriteFile(filepath.Join(base, f), []byte(body), 0o600))
	}
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	c.Sets[0].ExcludeFile = "photos.exclude"
	c.Disk = &config.Disk{Label: "offline", Sets: []string{"photos"}, CloudAccounts: []string{"acct:"}, URLFile: "secrets/hc-disk.url"}
	fakeBin(t, c, ranLog, "restic", `case "$*" in version) echo 'restic `+wantVersions["restic"]+`';; *) echo '[]';; esac`)
	fakeBin(t, c, ranLog, "rclone", `case "$*" in version) echo 'rclone v`+wantVersions["rclone"]+`';; *about*) echo '{"total":100,"used":50}';; *) echo '[]';; esac`)
	for _, tool := range diskTools {
		script(t, tools, tool, `echo '{"blockdevices":[{"name":"/dev/sdz1","label":"offline","uuid":"u1","type":"part"}]}'`) // lsblk's answer
	}
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	return c, ranLog
}

func fakeBin(t *testing.T, c *config.Config, ranLog, name, body string) {
	t.Helper()
	script(t, filepath.Join(c.General.BaseDir, "bin"), name, `echo "$*" >> `+ranLog+"\n"+body)
}

func TestDoctorPassesAndChangesNothing(t *testing.T) {
	c, _ := readyConfig(t)
	before := tree(t, c.General.BaseDir)
	var b bytes.Buffer
	if err := doctor(context.Background(), c, &b); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	if !maps.Equal(before, tree(t, c.General.BaseDir)) {
		t.Error("doctor changed base_dir")
	}
	for _, want := range []string{"main", "photos", "acct:", "u1"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "-secret") {
		t.Errorf("output shows a ping URL:\n%s", b.String())
	}
}

func TestDoctorExitCode(t *testing.T) {
	rclone := func(t *testing.T, c *config.Config, sub, answer string) { // answer to the subcommand sub, the rest as before
		p := filepath.Join(c.General.BaseDir, "bin", "rclone")
		mustDo(t, os.Rename(p, p+"-ok"))
		script(t, filepath.Dir(p), "rclone", `case "$*" in *`+sub+`*) `+answer+` ;; *) exec "$0-ok" "$@" ;; esac`)
	}
	file := func(t *testing.T, c *config.Config, name, body string) {
		mustDo(t, os.WriteFile(filepath.Join(c.General.BaseDir, name), []byte(body), 0o600))
	}
	for _, tt := range []struct {
		name  string
		spoil func(*testing.T, *config.Config)
		want  int
	}{
		{"remote config error", func(_ *testing.T, c *config.Config) { c.RemoteErr = errors.New("bad") }, exitcode.Usage},
		{"disk config error", func(_ *testing.T, c *config.Config) { c.DiskErr = errors.New("bad") }, exitcode.Usage},
		{"other restic version", func(t *testing.T, c *config.Config) {
			script(t, filepath.Join(c.General.BaseDir, "bin"), "restic", `case "$*" in version) echo 'restic 0.0.1';; *) echo '[]';; esac`)
		}, exitcode.Fail},
		{"loose secret", func(t *testing.T, c *config.Config) {
			mustDo(t, os.Chmod(filepath.Join(c.General.BaseDir, "secrets", "restic.pw"), 0o644))
		}, exitcode.Fail},
		{"missing cloud accounts' config", func(t *testing.T, c *config.Config) { mustDo(t, os.Remove(cloudConf(c.General.BaseDir))) }, exitcode.Fail},
		{"bad ping URL", func(t *testing.T, c *config.Config) { file(t, c, "secrets/hc.url", "daily http://h/d\n") }, exitcode.Fail},
		{"not the native remote", func(t *testing.T, c *config.Config) { file(t, c, "secrets/rclone.conf", "[inxt]\ntype = s3\n") }, exitcode.Fail},
		{"login rejected", func(t *testing.T, c *config.Config) { rclone(t, c, "lsjson", loginRejected) }, exitcode.Auth},
		{"no quota", func(t *testing.T, c *config.Config) { rclone(t, c, "about", `echo '{"total":0,"used":0}'`) }, exitcode.Fail},
		{"repo not created", func(t *testing.T, c *config.Config) {
			script(t, filepath.Join(c.General.BaseDir, "bin"), "restic", `case "$*" in version) echo 'restic `+wantVersions["restic"]+`';; *) exit 10;; esac`)
		}, exitcode.Fail},
		{"no disk plugged in: it only waits", func(t *testing.T, _ *config.Config) { noDisk(t) }, exitcode.OK},
		{"bad disk ping URL", func(t *testing.T, c *config.Config) { file(t, c, "secrets/hc-disk.url", "disk http://h/d\n") }, exitcode.Fail},
		{"account lists nothing", func(t *testing.T, c *config.Config) { rclone(t, c, " lsf ", ":") }, exitcode.Fail},
		{"exclude rsync cannot take", func(t *testing.T, c *config.Config) { file(t, c, "photos.exclude", "**/cache\n") }, exitcode.Fail},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := readyConfig(t)
			tt.spoil(t, c)
			var b bytes.Buffer
			if err := doctor(context.Background(), c, &b); exitcode.Code(err) != tt.want {
				t.Errorf("exit %d, want %d:\n%s", exitcode.Code(err), tt.want, b.String())
			}
		})
	}
}

// A config error of one copy is shown and leaves only that copy unchecked.
func TestDoctorChecksThePartWithoutErrors(t *testing.T) {
	bad := errors.New("first\nsecond")
	for name, tt := range map[string]struct {
		remoteErr, diskErr error
		checked, not       string // remotes given to rclone
	}{
		"remote": {bad, nil, "acct:", "inxt:"},
		"disk":   {nil, bad, "inxt:", "acct:"},
	} {
		t.Run(name, func(t *testing.T) {
			c, ranLog := readyConfig(t)
			c.RemoteErr, c.DiskErr = tt.remoteErr, tt.diskErr
			var b bytes.Buffer
			_ = doctor(context.Background(), c, &b)
			if !strings.Contains(b.String(), "first") || !strings.Contains(b.String(), "second") {
				t.Errorf("a config error is not shown:\n%s", b.String())
			}
			if ran, _ := os.ReadFile(ranLog); !strings.Contains(string(ran), tt.checked) || strings.Contains(string(ran), tt.not) {
				t.Errorf("want %s checked and %s not; ran:\n%s", tt.checked, tt.not, ran)
			}
		})
	}
}

func TestDoctorRunsNothingFromAnUntrustedTree(t *testing.T) {
	c, ranLog := readyConfig(t)
	mustDo(t, os.Chmod(filepath.Join(c.General.BaseDir, "bin"), 0o775))
	if err := doctor(context.Background(), c, io.Discard); exitcode.Code(err) != exitcode.Fail {
		t.Errorf("err = %v", err)
	}
	if ran, err := os.ReadFile(ranLog); err == nil {
		t.Errorf("ran:\n%s", ran)
	}
}
