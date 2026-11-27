package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const valid = `[general]
base_dir = "/srv/internxt-offsite"
drift_roots = ["/srv"]

[repos.crit]
remote = "offsite/restic-crit"
[repos.main]
remote = "offsite/restic-main"

[[set]]
name = "photos"
repo = "main"
order = 2
paths = ["/srv/photos"]
exclude_file = "etc/photos.exclude"
snapshot = "btrfs"
pre_hook = "etc/hooks/pre.sh"
sanity = { min_files = 1000, max_shrink_pct = 10 }

[[set]]
name = "crit"
repo = "crit"
paths = ["/srv/backups"]
retention = { daily = 30 }

[notify]
type = "healthchecks"
url_file = "secrets/hc.url"
`

func write(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadDefaults(t *testing.T) {
	c, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	if c.Schedule != want.Schedule || c.Bandwidth != want.Bandwidth || c.Seed != want.Seed ||
		c.Retention != want.Retention || c.Notify.Payload != "exit-code" {
		t.Errorf("defaults not applied: %+v", c)
	}
	if c.Sets[0].HookTimeout != DefaultHookTimeout || c.Sets[1].Retention == nil || c.Sets[1].Retention.Daily != 30 {
		t.Errorf("set defaults wrong: %+v", c.Sets)
	}
}

func TestLoadDecodeErrors(t *testing.T) {
	tests := []struct {
		name, doc, want string
	}{
		{"syntax", "[general\n", ":1:"},
		{"unknown key", valid + "bogus = 1\n", ":29:1: unknown key notify.bogus"},
		{"inline password", "[general]\nbase_dir = \"/x\"\npassword = \"p\"\n", ":3:1: general.password: inline secret not allowed"},
		{"type mismatch", "[bandwidth]\nconnections = \"two\"\n", ":2:"},
		{"bad duration", "[seed]\ntranche_target = \"20 hours\"\n", ":2:"},
		{"secret duration", "[seed]\ntranche_target = \"https://hc-ping.com/LEAKED\"\n", ":2:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := write(t, tt.doc)
			c, err := Load(p)
			if c != nil || err == nil || !strings.Contains(err.Error(), p+tt.want) || strings.Contains(err.Error(), "LEAKED") {
				t.Errorf("Load = %v, want error containing %q", err, p+tt.want)
			}
		})
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Error("missing file: want error")
	}
}

// A config from before the native backend gets one line for the whole [proxy] table.
func TestLoadOldProxyTable(t *testing.T) {
	const msg = `[proxy] is gone (the docker proxy was replaced by rclone's native internxt backend): delete the [proxy] table, then log in with "internxt-offsite config", option "l"`
	for _, tt := range []struct{ name, old, pos string }{
		{"table", "[proxy]\nimage = \"internxt/webdav:v1.6.10@sha256:<digest>\"\ntrash_mode = true\n\n", ":1:2: "},
		{"capitalised table", "[Proxy]\nimage = \"a\"\nTrash_Mode = true\n\n", ":1:2: "},
		{"dotted keys", "proxy.image = \"internxt/webdav:v1.6.10@sha256:<digest>\"\nproxy.trash_mode = true\n\n", ":1:1: "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := write(t, tt.old+valid)
			c, err := Load(p)
			if want := p + tt.pos + msg; c != nil || err == nil || err.Error() != want {
				t.Errorf("Load = %v, want exactly %q", err, want)
			}
		})
	}
}

func TestLoadValidationPosition(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"in file", strings.Replace(valid, `repo = "crit"`, `repo = "nope"`, 1), ":22: set[1].repo: unknown repo"},
		{"not in file", "", ": general.base_dir: must be"},
		{"explicit zero hook timeout", valid + "[[set]]\nname = \"x\"\nrepo = \"crit\"\npaths = [\"/srv/x\"]\nhook_timeout = \"0s\"\n", ":33: set[2].hook_timeout: must be a positive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := write(t, tt.doc)
			c, err := Load(p)
			if c == nil || err == nil || !strings.Contains(err.Error(), p+tt.want) {
				t.Errorf("Load = %v, want %q", err, p+tt.want)
			}
		})
	}
}

func TestWriteRoundTrip(t *testing.T) {
	c, err := Load(write(t, valid))
	if err != nil {
		t.Fatal(err)
	}
	c.General.DriftRoots = []string{"/srv"}
	c.General.DriftIgnore = []string{"/srv/media"}
	c.Bandwidth.Timetable = "00:00,25M 08:00,10M:off"
	c.Seed.TrancheTarget = Duration(90 * time.Minute)
	c.Escrow.Recipients = []string{"age1yubikey1qexample", "age1yubikey1qexample2"}

	p := filepath.Join(t.TempDir(), "out.toml")
	if err := Write(p, c); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, c) {
		t.Errorf("round trip:\n got %+v\nwant %+v", got, c)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("stat = %v, %v; want mode 0600", fi, err)
	}
	first, _ := os.ReadFile(p)
	if err := Write(p, got); err != nil {
		t.Fatal(err)
	}
	second, _ := os.ReadFile(p)
	if string(first) != string(second) {
		t.Errorf("unstable output:\n%s\n---\n%s", first, second)
	}
	if !strings.Contains(string(first), "1h30m") || strings.Contains(string(first), "1h30m0s") {
		t.Errorf("duration not human-readable:\n%s", first)
	}
	if err := Write(filepath.Join(t.TempDir(), "no", "dir.toml"), c); err == nil {
		t.Error("missing dir: want error")
	}
}

func TestDurationText(t *testing.T) {
	for in, want := range map[time.Duration]string{
		20 * time.Hour: "20h", 90 * time.Minute: "1h30m", time.Minute: "1m", 10 * time.Second: "10s", 0: "0s",
		time.Hour + time.Second: "1h0m1s",
	} {
		b, _ := Duration(in).MarshalText()
		if string(b) != want {
			t.Errorf("%v -> %q, want %q", in, b, want)
		}
	}
}
