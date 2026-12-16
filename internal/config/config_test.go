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
monitored_folders = ["/srv"]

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
expected_size = { min_files = 1000, max_shrink_pct = 10 }

[[set]]
name = "crit"
repo = "crit"
paths = ["/srv/backups"]
retention = { daily = 30 }

[alerts]
type = "healthchecks"
ping_urls_file = "secrets/hc.url"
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
		c.Retention != want.Retention {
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
		{"type mismatch", "[bandwidth]\nconnections = \"two\"\n", ":2:"},
		{"bad duration", "[initial_backup]\ntranche_target = \"20 hours\"\n", ":2:"},
		{"secret duration", "[initial_backup]\ntranche_target = \"https://hc-ping.com/LEAKED\"\n", ":2:"},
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

func TestLoadValidationPosition(t *testing.T) {
	tests := []struct{ name, doc, want string }{
		{"in file", strings.Replace(valid, `repo = "crit"`, `repo = "nope"`, 1), ":22: set[1].repo: unknown repo"},
		{"not in file", "", ": general.base_dir: must be"},
		{"unknown key", valid + "bogus = 1\n", ":29:1: unknown key alerts.bogus"},
		{"inline password", "[general]\nbase_dir = \"/x\"\npassword = \"p\"\n", ":3:1: general.password: inline secret not allowed"},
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
	if err := Write(filepath.Join(t.TempDir(), "no", "dir.toml"), c); err != nil { // the wizard relies on it
		t.Errorf("missing dir: %v", err)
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

// old is a config with every key that 0.5.0 renamed.
const old = `[general]
base_dir = "/srv/internxt-offsite"
drift_roots = ["/srv"]
drift_ignore = ["/srv/media"]
[repos]
seed = { remote = "offsite/seed" } # a repo may be named like an old key
[schedule]
run = "15 3 * * *"
[bandwidth]
timetable = "5M"
[seed]
tranche_target = "8h"
[verify]
seed_lag_weeks = 6
subset_t = 104
full_read = ["seed"]
drill_files = 3
drill_bytes = 100
[[set]]
name = "photos"
repo = "seed"
paths = ["/srv/photos"]
sanity = { min_files = 7, max_shrink_pct = 10 }
[[set]]
name = "docs"
repo = "seed"
paths = ["/srv/docs"]
[set.sanity]
min_bytes = 9
[notify]
type = "healthchecks"
url_file = "secrets/hc.url"
payload = "exit-code"
[escrow]
recipients = ["age1qexample"]
`

func TestLoadOldKeys(t *testing.T) {
	c, err := Load(write(t, old))
	if err != nil {
		t.Fatal(err)
	}
	want := Default()
	want.General = General{BaseDir: "/srv/internxt-offsite", DriftRoots: []string{"/srv"}, DriftIgnore: []string{"/srv/media"}}
	want.Repos = map[string]Repo{"seed": {Remote: "offsite/seed"}}
	want.Schedule.Run, want.Bandwidth.Timetable, want.Seed.TrancheTarget = "15 3 * * *", "5M", Duration(8*time.Hour)
	want.Verify = Verify{SeedLagWeeks: 6, SubsetT: 104, FullRead: []string{"seed"}, DrillFiles: 3, DrillBytes: 100}
	want.Sets = []Set{
		{Name: "photos", Repo: "seed", Paths: []string{"/srv/photos"}, HookTimeout: DefaultHookTimeout, Sanity: Sanity{MinFiles: 7, MaxShrinkPct: 10}},
		{Name: "docs", Repo: "seed", Paths: []string{"/srv/docs"}, HookTimeout: DefaultHookTimeout, Sanity: Sanity{MinBytes: 9}},
	}
	want.Notify = Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	want.Escrow.Recipients = []string{"age1qexample"}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("Load:\n got %+v\nwant %+v", c, want)
	}

	p := filepath.Join(t.TempDir(), "new.toml")
	if err := Write(p, c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if got := renameKeys(b); string(got) != string(b) || strings.Contains(string(b), "payload") {
		t.Errorf("Write kept old keys:\n%s", b)
	}
	if got, err := Load(p); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("reload = %+v, %v", got, err)
	}

	for name, tt := range map[string]struct{ doc, want string }{
		"both names":       {strings.Replace(old, "[seed]\n", "[seed]\nbatch_upload_time = \"9h\"\n", 1), ":13:"},
		"error line":       {strings.Replace(old, "subset_t = 104", "subset_t = 999", 1), ":15: verify.reread_cycle_weeks: must be"},
		"unknown payload":  {strings.Replace(old, "exit-code", "full", 1), ":33: alerts.payload: no longer exists"},
		"unknown old name": {strings.Replace(old, "drill_files", "drill_file", 1), ":17:1: unknown key verify.drill_file"},
	} {
		if _, err := Load(write(t, tt.doc)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tt.want)
		}
	}
}

// An error stops only the part of the config it is in; Write keeps [disk].
func TestLoadParts(t *testing.T) {
	disk := valid + "\n[disk]\nlabel = \"offline\"\nmount_point = \"/mnt/offline\"\nsets = [\"photos\", \"media\"]\n" +
		"retention = { daily = 30, weekly = 12, monthly = 6 }\n\n[[set]]\nname = \"media\"\npaths = [\"/srv/media\"]\n"
	c, err := Load(write(t, disk))
	if err != nil || c.Disk == nil || c.Sets[2].Repo != "" {
		t.Fatalf("Load = %+v, %v", c, err)
	}
	p := filepath.Join(t.TempDir(), "out.toml")
	if err := Write(p, c); err != nil {
		t.Fatal(err)
	}
	if got, err := Load(p); err != nil || !reflect.DeepEqual(got, c) {
		t.Errorf("reload = %+v, %v", got, err)
	}

	for name, tt := range map[string]struct {
		doc                  string
		shared, remote, disk bool // which errors are set
	}{
		"disk value":   {strings.Replace(disk, `label = "offline"`, `label = ""`, 1), false, false, true},
		"disk key":     {strings.Replace(disk, "[disk]\n", "[disk]\nbogus = 1\n", 1), false, false, true},
		"repos value":  {strings.Replace(disk, `remote = "offsite/restic-crit"`, `remote = "/x"`, 1), false, true, false},
		"set repo":     {strings.Replace(disk, `repo = "crit"`, `repo = "nope"`, 1), false, true, false},
		"schedule key": {disk + "[schedule]\nbogus = 1\n", false, true, false},
		"shared value": {strings.Replace(disk, `type = "healthchecks"`, `type = "x"`, 1), true, false, false},
		"shared key":   {strings.Replace(disk, "[general]\n", "[general]\nbogus = 1\n", 1), true, false, false},
	} {
		c, err := Load(write(t, tt.doc))
		if c == nil || err == nil || (c.SharedErr != nil) != tt.shared || (c.RemoteErr != nil) != tt.remote || (c.DiskErr != nil) != tt.disk {
			t.Errorf("%s: shared %v, remote %v, disk %v; err %v", name, c.SharedErr, c.RemoteErr, c.DiskErr, err)
		}
	}
}
