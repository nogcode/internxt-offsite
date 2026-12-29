package config

import (
	"slices"
	"strings"
	"testing"
)

const uuidA, uuidB = "0a0a0a0a-1111-2222-3333-444444444444", "0b0b0b0b-1111-2222-3333-444444444444"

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

// Each bad value is reported under its own key and no other, and a secret in it is never printed.
func TestValidateNamesTheKeyInError(t *testing.T) {
	tests := []struct {
		name string
		edit func(c *Config)
		key  string // the one key in error; "" means valid
	}{
		{"valid", func(*Config) {}, ""},
		{"disk", withDisk(func(*Config) {}), ""},
		{"disk-only set", withDisk(func(c *Config) { c.Sets[0].Repo = "" }), ""},
		{"no repo, not on the disk", withDisk(func(c *Config) { c.Sets[1].Repo = "" }), "set[1].repo"},
		{"disk no label", withDisk(func(c *Config) { c.Disk.Label = "" }), "disk.label"},
		{"disk mount root", withDisk(func(c *Config) { c.Disk.MountPoint = "/" }), "disk.mount_point"},
		{"disk mount in base", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/internxt-offsite/mnt" }), "disk.mount_point"},
		{"disk mount in set", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/photos/mnt" }), "disk.mount_point"},
		{"disk mount in remote set", withDisk(func(c *Config) { c.Disk.MountPoint = "/srv/crit/mnt" }), "disk.mount_point"},
		{"disk sets nested", withDisk(func(c *Config) {
			c.Sets[1].Paths = []string{"/srv/photos/raw"}
			c.Disk.Sets = append(c.Disk.Sets, "crit-extra")
		}), "disk.sets"},
		{"disk unknown set", withDisk(func(c *Config) { c.Disk.Sets = []string{"nope"} }), "disk.sets[0]"},
		{"disk account", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct"} }), "disk.cloud_accounts[0]"},
		{"disk account escapes", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct:../x"} }), "disk.cloud_accounts[0]"},
		{"disk account folder", withDisk(func(c *Config) { c.Disk.CloudAccounts = []string{"acct:", "my-acct2:Docs/A"} }), ""},
		{"disk cron", withDisk(func(c *Config) { c.Disk.Schedule = "0 1 * *" }), "disk.schedule"},
		{"disk ping file", withDisk(func(c *Config) { c.Disk.URLFile = "/x" }), "disk.ping_urls_file"},
		{"disk names", withDisk(func(c *Config) { c.Disk.Names = map[string]string{uuidA: "one", uuidB: "two"} }), ""},
		{"disk name of half a UUID", withDisk(func(c *Config) { c.Disk.Names = map[string]string{uuidA[:8]: "one"} }), "disk.names." + uuidA[:8]},
		{"disk name twice", withDisk(func(c *Config) { c.Disk.Names = map[string]string{uuidA: "one", uuidB: "one"} }), "disk.names." + uuidB},
		{"disk name empty", withDisk(func(c *Config) { c.Disk.Names = map[string]string{uuidA: " "} }), "disk.names." + uuidA},
		{"disk yearly", withDisk(func(c *Config) { c.Disk.Retention.Yearly = 1 }), "disk.retention.yearly"},
		{"disk no retention", withDisk(func(c *Config) { c.Disk.Retention = Keep{} }), "disk.retention"},
		{"no sets", func(c *Config) { c.Sets = nil }, "set"},
		{"bad set name", func(c *Config) { c.Sets[0].Name = "Photos" }, "set[0].name"},
		{"duplicate set", func(c *Config) { c.Sets[1].Name = "photos" }, "set[1].name"},
		{"seed tag as set name", func(c *Config) { c.Sets[0].Name = "seed-complete" }, "set[0].name"},
		{"keep tag as set name", func(c *Config) { c.Sets[1].Name = "pre-upgrade" }, "set[1].name"},
		{"unknown repo", func(c *Config) { c.Sets[0].Repo = "x" }, "set[0].repo"},
		{"bad repo name", func(c *Config) { c.Repos["Main_1"] = Repo{Remote: "r"} }, "repos.Main_1"},
		{"absolute remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "/offsite"} }, "repos.crit.remote"},
		{"escaping remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "../x"} }, "repos.crit.remote"},
		{"drive root remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "."} }, "repos.crit.remote"},
		{"shared remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite/restic-main"} }, "repos.main.remote"},
		{"nested remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite"} }, "repos.main.remote"},
		{"sibling remote", func(c *Config) { c.Repos["crit"] = Repo{Remote: "offsite/restic-main2"} }, ""},
		{"drift ok", func(c *Config) { c.General.DriftIgnore = []string{"/srv/tmp"} }, ""},
		{"no drift root", func(c *Config) { c.General.DriftRoots = nil }, "general.monitored_folders"},
		{"relative drift root", func(c *Config) { c.General.DriftRoots = []string{"/srv", "srv"} }, "general.monitored_folders[1]"},
		{"unclean drift ignore", func(c *Config) { c.General.DriftIgnore = []string{"/srv/"} }, "general.unmonitored_paths[0]"},
		{"relative base", func(c *Config) { c.General.BaseDir = "base" }, "general.base_dir"},
		{"empty base", func(c *Config) { c.General.BaseDir = "" }, "general.base_dir"},
		{"space in base", func(c *Config) { c.General.BaseDir = "/srv/my backup" }, "general.base_dir"},
		{"no paths", func(c *Config) { c.Sets[0].Paths = nil }, "set[0].paths"},
		{"relative path", func(c *Config) { c.Sets[0].Paths = []string{"data"} }, "set[0].paths[0]"},
		{"unclean path", func(c *Config) { c.Sets[0].Paths = []string{"/srv/x/../etc"} }, "set[0].paths[0]"},
		{"root", func(c *Config) { c.Sets[0].Paths = []string{"/"} }, "set[0].paths[0]"},
		{"etc", func(c *Config) { c.Sets[0].Paths = []string{"/etc"} }, "set[0].paths[0]"},
		{"base dir", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite"} }, "set[0].paths[0]"},
		{"inside base", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite/state"} }, "set[0].paths[0]"},
		{"secrets", func(c *Config) { c.Sets[1].Paths = []string{"/srv/internxt-offsite/secrets"} }, "set[1].paths[0]"},
		{"parent of base", func(c *Config) { c.Sets[0].Paths = []string{"/srv"} }, "set[0].paths[0]"},
		{"sibling of base", func(c *Config) { c.Sets[0].Paths = []string{"/srv/internxt-offsite2"} }, ""},
		{"bad cron", func(c *Config) { c.Schedule.Run = "30 4 * *" }, "schedule.backup"},
		{"bad verify cron", func(c *Config) { c.Schedule.Verify = "61 * * * *" }, "schedule.verify"},
		{"bad maintenance cron", func(c *Config) { c.Schedule.Maintenance = "" }, "schedule.maintenance"},
		{"negative retries", func(c *Config) { c.Schedule.MaxRetries = -1 }, "schedule.max_retries"},
		{"cron descriptor", func(c *Config) { c.Schedule.Run = "@every 1s" }, "schedule.backup"},
		{"cron tz", func(c *Config) { c.Schedule.Run = "CRON_TZ=UTC 30 4 * * *" }, "schedule.backup"},
		{"cron dom and dow", func(c *Config) { c.Schedule.Maintenance = "0 7 1-7 * 0" }, "schedule.maintenance"},
		{"cron dom only", func(c *Config) { c.Schedule.Maintenance = "0 7 1-7 * *" }, ""},
		{"cron dom step with dow", func(c *Config) { c.Schedule.Maintenance = "0 7 */2 * 0" }, "schedule.maintenance"},
		{"cron dow step with dom", func(c *Config) { c.Schedule.Maintenance = "0 7 1 * */2" }, "schedule.maintenance"},
		{"cron dom step only", func(c *Config) { c.Schedule.Maintenance = "0 7 */2 * *" }, ""},
		{"cron dow only", func(c *Config) { c.Schedule.Maintenance = "0 7 * * 0" }, ""},
		{"cron dom question with dow", func(c *Config) { c.Schedule.Maintenance = "0 7 ? * 0" }, ""},
		{"cron secret redacted", func(c *Config) { c.Schedule.Run = "https://hc-ping.com/LEAKED x" }, "schedule.backup"},
		{"timetable secret redacted", func(c *Config) { c.Bandwidth.Timetable = "https://u:LEAKED@h" }, "bandwidth.speed_limits"},
		{"connections 0", func(c *Config) { c.Bandwidth.Connections = 0 }, "bandwidth.connections"},
		{"connections 9", func(c *Config) { c.Bandwidth.Connections = 9 }, "bandwidth.connections"},
		{"connections 8", func(c *Config) { c.Bandwidth.Connections = 8 }, ""},
		{"bad timetable", func(c *Config) { c.Bandwidth.Timetable = "25 MB" }, "bandwidth.speed_limits"},
		{"zero tranche", func(c *Config) { c.Seed.TrancheTarget = 0 }, "initial_backup.batch_upload_time"},
		{"negative retention", func(c *Config) { c.Retention.Default.Daily = -1 }, "retention.default.daily"},
		{"negative set retention", func(c *Config) { c.Sets[0].Retention = &Keep{Daily: 1, Weekly: -1} }, "set[0].retention.weekly"},
		{"zero retention", func(c *Config) { c.Retention.Default = Keep{} }, "retention.default"},
		{"set retention zero", func(c *Config) { c.Sets[0].Retention = &Keep{} }, "set[0].retention"},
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
		{"old payload", func(c *Config) { c.Notify.Payload = "full" }, "alerts.payload"},
		{"hc no url file", func(c *Config) { c.Notify.Type = "healthchecks" }, "alerts.ping_urls_file"},
		{"hc url file outside secrets", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "etc/hc.url" }, "alerts.ping_urls_file"},
		{"hc url file escapes", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/../../hc" }, "alerts.ping_urls_file"},
		{"hc url file dotdot", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/../etc/config.toml" }, "alerts.ping_urls_file"},
		{"hc url file is dir", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/" }, "alerts.ping_urls_file"},
		{"hc ok", func(c *Config) { c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/hc.url" }, ""},
		{"hc url inline", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/https://hc-ping.com/uuid"
		}, "alerts.ping_urls_file"},
		{"self-hosted hc url inline", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "secrets/https://hc.example.org/ping/uuid"
		}, "alerts.ping_urls_file"},
		{"self-hosted hc url redacted", func(c *Config) { c.Schedule.Run = "https://hc.example.org/ping/LEAKED x" }, "schedule.backup"},
		{"ping without slashes", func(c *Config) { c.Sets[0].PreHook = "etc/hooks/ping.sh" }, ""},
		{"path through a ping dir", func(c *Config) { c.Sets[0].Paths = []string{"/srv/ping/x"} }, ""},
		{"hc url as url file", func(c *Config) {
			c.Notify.Type, c.Notify.URLFile = "healthchecks", "https://hc-ping.com/LEAKED"
		}, "alerts.ping_urls_file"},
		{"secret path", func(c *Config) { c.Sets[0].Paths = []string{"https://u:LEAKED@x"} }, "set[0].paths[0]"},
		{"age secret key", func(c *Config) { c.Escrow.Recipients = []string{"AGE-SECRET-KEY-1LEAKED"} }, "recovery_kit.public_keys[0]"},
		{"bad recipient", func(c *Config) { c.Escrow.Recipients = []string{"bogus"} }, "recovery_kit.public_keys[0]"},
		{"recipients ok", func(c *Config) { c.Escrow.Recipients = []string{"age1qexample", "age1yubikey1qexample"} }, ""},
		{"url with password", func(c *Config) { c.Sets[0].PreHook = "https://u:p@registry/x" }, "set[0].pre_hook"},
		{"secret in repo", func(c *Config) { c.Repos["crit"] = Repo{Remote: "hc-ping.com"} }, "repos.crit.remote"},
		{"smallest limits", func(c *Config) {
			c.Bandwidth.Connections = 1
			c.Verify = Verify{SeedLagWeeks: 1, SubsetT: 1, DrillFiles: 1, DrillBytes: 1}
		}, ""},
		{"zero lag", func(c *Config) { c.Verify.SeedLagWeeks = 0 }, "verify.max_unverified_weeks"},
		{"cycle 1", func(c *Config) { c.Verify.SubsetT = 1 }, ""},
		{"cycle 256", func(c *Config) { c.Verify.SubsetT = 256 }, ""},
		{"cycle 0", func(c *Config) { c.Verify.SubsetT = 0 }, "verify.reread_cycle_weeks"},
		{"cycle 257", func(c *Config) { c.Verify.SubsetT = 257 }, "verify.reread_cycle_weeks"},
		{"full reread", func(c *Config) { c.Verify.FullRead = []string{"crit"} }, ""},
		{"full reread unknown", func(c *Config) { c.Verify.FullRead = []string{"x"} }, "verify.full_reread_repos[0]"},
		{"full reread twice", func(c *Config) { c.Verify.FullRead = []string{"crit", "crit"} }, "verify.full_reread_repos[1]"},
		{"zero restore test files", func(c *Config) { c.Verify.DrillFiles = 0 }, "verify.restore_test_files"},
		{"zero restore test bytes", func(c *Config) { c.Verify.DrillBytes = 0 }, "verify.restore_test_max_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.edit(c)
			v := c.check("", nil)
			var want []string
			if tt.key != "" {
				want = []string{tt.key}
			}
			if got := slices.Compact(v.keys); !slices.Equal(got, want) {
				t.Errorf("keys in error = %q, want %q: %v", got, want, v.errs)
			}
			if err := c.Validate(); (err != nil) != (tt.key != "") {
				t.Errorf("Validate = %v", err)
			} else if err != nil && strings.Contains(err.Error(), "LEAKED") {
				t.Errorf("the error leaks the secret: %v", err)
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

// restic splits rclone.program on these, so a base_dir with one would run something else.
func TestSplitSafe(t *testing.T) {
	for _, c := range []string{" ", "\t", "\n", "\u00a0", `"`, "'", `\`, ","} {
		if SplitSafe("/srv/a"+c+"b") == nil {
			t.Errorf("%q accepted in a path", c)
		}
	}
	if err := SplitSafe("/srv/copia-año"); err != nil {
		t.Error(err)
	}
}
