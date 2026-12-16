package config

import (
	"strings"
	"testing"
)

func base() *Config {
	c := Default()
	c.General.BaseDir = "/srv/internxt-offsite"
	c.General.DriftRoots = []string{"/srv"}
	c.Repos = map[string]Repo{"crit": {Remote: "offsite/restic-crit"}, "main": {Remote: "offsite/restic-main"}}
	c.Sets = []Set{
		{Name: "photos", Repo: "main", Paths: []string{"/srv/photos"}, HookTimeout: DefaultHookTimeout},
		{Name: "crit-extra", Repo: "crit", Paths: []string{"/srv/crit"}, HookTimeout: DefaultHookTimeout},
	}
	c.Notify.Type = "none"
	return c
}

func withDisk(edit func(c *Config)) func(c *Config) {
	return func(c *Config) {
		c.Disk = &Disk{Label: "offline", MountPoint: "/mnt/offline", Sets: []string{"photos"}, Retention: Keep{Daily: 30, Weekly: 12, Monthly: 6}}
		edit(c)
	}
}

func TestValidate(t *testing.T) {
	tests := []struct {
		name string
		edit func(c *Config)
		want string // substring of the error; "" means valid
	}{
		{"valid", func(*Config) {}, ""},
		{"disk", withDisk(func(*Config) {}), ""},
		{"disk-only set", withDisk(func(c *Config) { c.Sets[0].Repo = "" }), ""},
		{"no repo, not on the disk", withDisk(func(c *Config) { c.Sets[1].Repo = "" }), "set[1].repo: name a repo"},
		{"disk no label", withDisk(func(c *Config) { c.Disk.Label = "" }), "disk.label"},
		{"disk mount root", withDisk(func(c *Config) { c.Disk.MountPoint = "/" }), "disk.mount_point: must be a full path"},
		{"disk mount in base", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/internxt-offsite/mnt" }), "disk.mount_point: \"/srv/internxt-offsite/mnt\" overlaps"},
		{"disk mount in set", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/photos/mnt" }), "disk.mount_point"},
		{"disk mount in remote set", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/crit/mnt" }), "disk.mount_point"},
		{"disk sets nested", withDisk(func(c *Config) {
			c.Sets[1].Paths = []string{"/srv/photos/raw"}
			c.Disk.Sets = append(c.Disk.Sets, "crit-extra")
		}), `disk.sets: "/srv/photos" and "/srv/photos/raw" overlap`},
		{"disk unknown set", withDisk(func(c *Config) { c.Disk.Sets = []string{"nope"} }), "disk.sets[0]: unknown set"},
		{"disk account", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct"} }), "disk.cloud_accounts[0]"},
		{"disk account escapes", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct:../x"} }), "disk.cloud_accounts[0]"},
		{"disk account folder", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct:", "my-acct2:Docs/A"} }), ""},
		{"disk cron", withDisk(func(c *Config) { c.Disk.Schedule = "0 1 * *" }), "disk.schedule: invalid cron"},
		{"disk ping file", withDisk(func(c *Config) { c.Disk.URLFile = "/x" }), "disk.ping_urls_file"},
		{"disk yearly", withDisk(func(c *Config) { c.Disk.Retention.Yearly = 1 }), "disk.retention.yearly"},
		{"disk no retention", withDisk(func(c *Config) { c.Disk.Retention = Keep{} }), "disk.retention: at least one"},
		{"no sets", func(c *Config) { c.Sets = nil }, "set: at least one"},
		{"bad set name", func(c *Config) { c.Sets[0].Name = "Photos" }, "set[0].name: use only a-z"},
		{"empty set name", func(c *Config) { c.Sets[0].Name = "" }, "set[0].name: use only a-z"},
		{"duplicate set", func(c *Config) { c.Sets[1].Name = "photos" }, "set[1].name: duplicate"},
		{"seed tag as set name", func(c *Config) { c.Sets[0].Name = "seed-complete" }, "set[0].name: \"seed-complete\" is reserved"},
		{"keep tag as set name", func(c *Config) { c.Sets[1].Name = "pre-upgrade" }, "set[1].name: \"pre-upgrade\" is reserved"},
		{"unknown repo", func(c *Config) { c.Sets[0].Repo = "x" }, "set[0].repo: unknown repo"},
		{"bad repo name", func(c *Config) { c.Repos["Main_1"] = Repo{Remote: "r"} }, "repos.Main_1: use only a-z"},
		{"absolute remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "/offsite"} }, "repos.crit.remote"},
		{"escaping remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "../x"} }, "repos.crit.remote"},
		{"empty remote", func(c *Config) { c.Repos["crit"] = Repo{} }, "repos.crit.remote"},
		{"drive root remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "."} }, "repos.crit.remote"},
		{"unclean remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite/x/../y"} }, "repos.crit.remote"},
		{"shared remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite/restic-main"} }, `repos.main.remote: "offsite/restic-main" overlaps repo crit`},
		{"nested remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite"} }, "overlaps repo crit"},
		{"sibling remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite/restic-main2"} }, ""},
		{"drift ok", func(c *Config) { c.General.DriftIgnore = []string{"/srv/tmp"} }, ""},
		{"no drift root", func(c *Config) { c.General.DriftRoots = nil }, "general.monitored_folders: list at least one folder to monitor"},
		{"relative drift root", func(c *Config) { c.General.DriftRoots = []string{"/srv", "srv"} }, "general.monitored_folders[1]: must be a full path"},
		{"unclean drift ignore", func(c *Config) { c.General.DriftIgnore = []string{"/srv/"} }, "general.unmonitored_paths[0]: must be a full path"},
		{"relative base", func(c *Config) { c.General.BaseDir = "base" }, "general.base_dir"},
		{"empty base", func(c *Config) { c.General.BaseDir = "" }, "general.base_dir"},
		{"space in base", func(c *Config) { c.General.BaseDir = "/srv/my backup" }, "general.base_dir: must not contain whitespace"},
		{"tab in base", func(c *Config) { c.General.BaseDir = "/srv/a\tb" }, "restic would split"},
		{"newline in base", func(c *Config) { c.General.BaseDir = "/srv/a\nb" }, "restic would split"},
		{"nbsp in base", func(c *Config) { c.General.BaseDir = "/srv/a\u00a0b" }, "restic would split"},
		{"quote in base", func(c *Config) { c.General.BaseDir = `/srv/a"b` }, "restic would split"},
		{"apostrophe in base", func(c *Config) { c.General.BaseDir = "/srv/a'b" }, "restic would split"},
		{"backslash in base", func(c *Config) { c.General.BaseDir = `/srv/a\b` }, "restic would split"},
		{"comma in base", func(c *Config) { c.General.BaseDir = "/srv/a,b" }, "restic would split"},
		{"non-ascii base", func(c *Config) { c.General.BaseDir = "/srv/copia-año" }, ""},
		{"no paths", func(c *Config) { c.Sets[0].Paths = nil }, "set[0].paths: at least one"},
		{"relative path", func(c *Config) { c.Sets[0].Paths = []string{"data"} }, "set[0].paths[0]: must be a full path"},
		{"unclean path", func(c *Config) { c.Sets[0].Paths = []string{"/srv/x/../etc"} }, "set[0].paths[0]: must be a full path"},
		{"trailing slash", func(c *Config) { c.Sets[0].Paths = []string{"/srv/x/"} }, "set[0].paths[0]: must be a full path"},
		{"root", func(c *Config) { c.Sets[0].Paths = []string{"/"} }, `overlaps never-backed-up path "/"`},
		{"etc", func(c *Config) { c.Sets[0].Paths = []string{"/etc"} }, `path "/etc"`},
		{"under usr", func(c *Config) { c.Sets[0].Paths = []string{"/usr/local"} }, `path "/usr"`},
		{"root home", func(c *Config) { c.Sets[0].Paths = []string{"/root"} }, `path "/root"`},
		{"base dir", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite"} }, "never-backed-up"},
		{"inside base", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite/state"} }, "never-backed-up"},
		{"secrets", func(c *Config) { c.Sets[1].Paths = []string{"/srv/internxt-offsite/secrets"} }, "set[1].paths[0]"},
		{"parent of base", func(c *Config) { c.Sets[0].Paths = []string{"/srv"} }, "never-backed-up"},
		{"sibling of base", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite2"} }, ""},
		{"bad cron", func(c *Config) { c.Schedule.Run = "30 4 * *" }, "schedule.backup: invalid cron"},
		{"bad verify cron", func(c *Config) { c.Schedule.Verify = "61 * * * *" }, "schedule.verify"},
		{"bad maintenance cron", func(c *Config) { c.Schedule.Maintenance = "" }, "schedule.maintenance"},
		{"cron descriptor", func(c *Config) { c.Schedule.Run = "@every 1s" }, "schedule.backup: invalid cron"},
		{"cron tz", func(c *Config) { c.Schedule.Run = "CRON_TZ=UTC 30 4 * * *" }, "schedule.backup: invalid cron"},
		{"cron dom and dow", func(c *Config) { c.Schedule.Maintenance = "0 7 1-7 * 0" }, "not both"},
		{"cron dom only", func(c *Config) { c.Schedule.Maintenance = "0 7 1-7 * *" }, ""},
		{"cron dom step with dow", func(c *Config) { c.Schedule.Maintenance = "0 7 */2 * 0" }, "not both"},
		{"cron dow step with dom", func(c *Config) { c.Schedule.Maintenance = "0 7 1 * */2" }, "not both"},
		{"cron dom step only", func(c *Config) { c.Schedule.Maintenance = "0 7 */2 * *" }, ""},
		{"cron dow only", func(c *Config) { c.Schedule.Maintenance = "0 7 * * 0" }, ""},
		{"cron dom question with dow", func(c *Config) { c.Schedule.Maintenance = "0 7 ? * 0" }, ""},
		{"cron secret redacted", func(c *Config) { c.Schedule.Run = "https://hc-ping.com/LEAKED x" }, "schedule.backup: invalid cron"},
		{"timetable secret redacted", func(c *Config) { c.Bandwidth.Timetable = "https://u:LEAKED@h" }, "bandwidth.speed_limits"},
		{"connections 0", func(c *Config) { c.Bandwidth.Connections = 0 }, "bandwidth.connections"},
		{"connections 9", func(c *Config) { c.Bandwidth.Connections = 9 }, "bandwidth.connections"},
		{"connections 8", func(c *Config) { c.Bandwidth.Connections = 8 }, ""},
		{"bad timetable", func(c *Config) { c.Bandwidth.Timetable = "25 MB" }, "bandwidth.speed_limits"},
		{"zero tranche", func(c *Config) { c.Seed.TrancheTarget = 0 }, "initial_backup.batch_upload_time"},
		{"negative retention", func(c *Config) { c.Retention.Default.Daily = -1 }, "retention.default.daily: must be >= 0"},
		{"negative set retention", func(c *Config) { c.Sets[0].Retention = &Keep{Daily: 1, Weekly: -1} }, "set[0].retention.weekly: must be >= 0"},
		{"zero retention", func(c *Config) { c.Retention.Default = Keep{} }, "retention.default: at least one"},
		{"set retention zero", func(c *Config) { c.Sets[0].Retention = &Keep{} }, "set[0].retention: at least one"},
		{"set retention ok", func(c *Config) { c.Sets[0].Retention = &Keep{Daily: 30} }, ""},
		{"shrink 101", func(c *Config) { c.Sets[0].Sanity.MaxShrinkPct = 101 }, "set[0].expected_size.max_shrink_pct"},
		{"shrink -1", func(c *Config) { c.Sets[0].Sanity.MaxShrinkPct = -1 }, "set[0].expected_size.max_shrink_pct"},
		{"shrink 100", func(c *Config) { c.Sets[0].Sanity.MaxShrinkPct = 100 }, ""},
		{"min files", func(c *Config) { c.Sets[0].Sanity.MinFiles = -1 }, "set[0].expected_size.min_files"},
		{"min bytes", func(c *Config) { c.Sets[0].Sanity.MinBytes = -1 }, "set[0].expected_size.min_bytes"},
		{"hook timeout", func(c *Config) { c.Sets[0].HookTimeout = 0 }, "set[0].hook_timeout"},
		{"snapshot", func(c *Config) { c.Sets[0].Snapshot = "zfs" }, "set[0].snapshot"},
		{"exclude escapes", func(c *Config) { c.Sets[0].ExcludeFile = "../x.exclude" }, "set[0].exclude_file"},
		{"exclude absolute", func(c *Config) { c.Sets[0].ExcludeFile = "/etc/x.exclude" }, "set[0].exclude_file"},
		{"pre hook escapes", func(c *Config) { c.Sets[0].PreHook = "etc/../../x.sh" }, "set[0].pre_hook"},
		{"post hook", func(c *Config) { c.Sets[0].PostHook = "/tmp/x.sh" }, "set[0].post_hook"},
		{"hooks ok", func(c *Config) { c.Sets[0].PreHook, c.Sets[0].ExcludeFile = "etc/hooks/pre.sh", "etc/x.exclude" }, ""},
		{"notify type", func(c *Config) { c.Notify.Type = "" }, "alerts.type"},
		{"old payload", func(c *Config) { c.Notify.Payload = "full" }, "alerts.payload: no longer exists"},
		{"hc no url file", func(c *Config) { c.Notify.Type = "healthchecks" }, "alerts.ping_urls_file"},
		{"hc url file outside secrets", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "etc/hc.url" }, "alerts.ping_urls_file"},
		{"hc url file escapes", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/../../hc" }, "alerts.ping_urls_file"},
		{"hc url file dotdot", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/../etc/config.toml" }, "alerts.ping_urls_file"},
		{"hc url file is dir", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/" }, "alerts.ping_urls_file"},
		{"hc ok", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/hc.url" }, ""},
		{"hc url inline", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/https://hc-ping.com/uuid"
		}, "alerts.ping_urls_file: looks like an inline secret"},
		{"self-hosted hc url inline", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/https://hc.example.org/ping/uuid"
		}, "alerts.ping_urls_file: looks like an inline secret"},
		{"self-hosted hc url redacted", func(c *Config) { c.Schedule.Run = "https://hc.example.org/ping/LEAKED x" }, "schedule.backup: invalid cron"},
		{"ping without slashes", func(c *Config) { c.Sets[0].PreHook = "etc/hooks/ping.sh" }, ""},
		{"path through a ping dir", func(c *Config) { c.Sets[0].Paths = []string{"/srv/ping/x"} }, ""},
		{"hc url as url file", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "https://hc-ping.com/LEAKED"
		}, "alerts.ping_urls_file: must be a file under secrets/"},
		{"secret path", func(c *Config) { c.Sets[0].Paths = []string{"https://u:LEAKED@x"} }, "set[0].paths[0]: must be"},
		{"age secret key", func(c *Config) { c.Escrow.Recipients = []string{"AGE-SECRET-KEY-1LEAKED"} }, "recovery_kit.public_keys[0]: looks like an inline secret"},
		{"bad recipient", func(c *Config) { c.Escrow.Recipients = []string{"bogus"} }, "recovery_kit.public_keys[0]: not an age public key"},
		{"recipients ok", func(c *Config) { c.Escrow.Recipients = []string{"age1qexample", "age1yubikey1qexample"} }, ""},
		{"url with password", func(c *Config) { c.Sets[0].PreHook = "https://u:p@registry/x" }, "set[0].pre_hook: looks like an inline secret"},
		{"secret in repo", func(c *Config) { c.Repos["crit"] = Repo{Remote: "hc-ping.com"} }, "repos.crit.remote: looks like"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.edit(c)
			err := c.Validate()
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("error = %v, want %q", err, tt.want)
			case err != nil && strings.Contains(err.Error(), "LEAKED"):
				t.Errorf("error leaks the secret: %v", err)
			}
		})
	}
}

func TestCheckTimetable(t *testing.T) {
	tests := []struct {
		in string
		ok bool
	}{
		{"25M", true},
		{"512k", true},
		{"off", true},
		{"1.5M", true},
		{"10M:off", true},
		{"00:00,25M", true},
		{"00:00,25M 08:00,10M:off 23:30,off", true},
		{"", false},
		{"25MB", false},
		{"-1M", false},
		{"1M:2M:3M", false},
		{"24:00,25M", false},
		{"8:00,25M", false},
		{"08:60,25M", false},
		{"08:00,25M,1M", false},
		{"08:00,", false},
		{"25M 08:00,10M", false},
		{"Mon-08:00,10M", true},
		{"mon-08:00,10M sunday-20:00,off 08:00,1M", true},
		{"Mo-08:00,10M", false},
		{"Mon08:00,10M", false},
		{"Mon-8:00,10M", false},
		{"Mon-08:00-1,10M", false},
		{"Mon-08:00", false},
	}
	for _, tt := range tests {
		if err := checkTimetable(tt.in); (err == nil) != tt.ok {
			t.Errorf("checkTimetable(%q) = %v, want ok=%v", tt.in, err, tt.ok)
		}
	}
}

func TestLine(t *testing.T) {
	v := &checker{lines: map[string]int{"set[1]": 20, "set[1].paths": 22, "general.base_dir": 2}}
	for key, want := range map[string]int{
		"set[1].paths[3]": 22, "set[1].repo": 20, "set[2].name": 0, "general.base_dir": 2, "alerts.type": 0,
	} {
		if got := v.line(key); got != want {
			t.Errorf("line(%q) = %d, want %d", key, got, want)
		}
	}
}
