package wizard

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
)

// fakeSetup is Deps for a base under a temp dir: Install lays it out with a
// starter config and an rclone that lists, the login writes the conf, Btrfs
// accepts the paths in snap, and Alerts accepts the key "rw".
type fakeSetup struct {
	snap     []string
	apps     []App
	installs int
	start    []bool // Finish's start, per call
}

func (f *fakeSetup) deps(t *testing.T) Deps {
	return Deps{
		Install: func(base string) error {
			f.installs++
			for _, d := range []string{"bin", "etc", "logs"} {
				if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
					return err
				}
			}
			if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte("#!/bin/sh\n[ \"$1\" = lsjson ] && exit 0\nexit 9\n"), 0o755); err != nil { //nolint:gosec // test executable
				return err
			}
			cfg := filepath.Join(base, "etc", "config.toml")
			if _, err := os.Stat(cfg); err == nil {
				return nil
			}
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}, "main": {Remote: "offsite/restic-main"}}
			c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url", Payload: "exit-code"}
			return config.Write(cfg, c)
		},
		Launch: func(_, conf, _ string, _ ...string) error {
			return os.WriteFile(conf, []byte(internxtConf), 0o600)
		},
		Btrfs: func(_ context.Context, _ string, paths []string) error {
			if slices.Contains(f.snap, paths[0]) {
				return nil
			}
			return errors.New(`snapshot ` + paths[0] + `: on "ext4" filesystem at /, not btrfs`)
		},
		Apps: func(context.Context) ([]App, error) { return f.apps, nil },
		Alerts: func(_ context.Context, key string) ([]byte, error) {
			if key != "rw" {
				return nil, errors.New("healthchecks daily: the API key was refused: create a read-write key in Project Settings › API Access")
			}
			return []byte("daily https://hc-ping.com/d\nseed https://hc-ping.com/s\n"), nil
		},
		Finish: func(_ context.Context, c *config.Config, _ io.Writer, start bool) error {
			if err := c.Validate(); err != nil {
				t.Errorf("Finish got an invalid config: %v", err)
			}
			f.start = append(f.start, start)
			return nil
		},
	}
}

func fixPassword(t *testing.T, pw string) {
	t.Helper()
	old := newPassword
	newPassword = func() string { return pw }
	t.Cleanup(func() { newPassword = old })
}

func TestSetup(t *testing.T) {
	fixPassword(t, "PW26CHARSPW26CHARSPW26CHAR")
	dir := t.TempDir()
	base, root := filepath.Join(dir, "base"), filepath.Join(dir, "data")
	photos, docs, other := filepath.Join(root, "My Photos"), filepath.Join(root, "docs"), filepath.Join(root, "other")
	for _, d := range []string{filepath.Join(photos, "2024"), docs, other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakeSetup{snap: []string{docs}, apps: []App{
		{"gallery", []string{filepath.Join(docs, "gallery", "compose.yaml"), filepath.Join(docs, "gallery", "override.yaml")}},
		{"web", []string{filepath.Join(photos, "web", "compose.yaml")}},
		{"elsewhere", []string{filepath.Join(other, "compose.yaml")}},
		{"Bad Name", []string{filepath.Join(docs, "compose.yaml")}},
	}}

	in := lines("relative", base, // base: refused, then taken
		"me@example.com", "hunter2", "123456", // first login
		"nope", "PW26CHARSPW26CHARSPW26CHAR", // the password pasted back
		"/does/not/exist", photos, filepath.Join(photos, "2024"), "/etc", docs, "") + // folders
		keys(down, enter, down, enter) + // mark docs as important, Continue
		keys(enter) + // web in photos, which has no snapshot: stop it
		keys(enter) + // the rest of data/ is not backed up: yes
		lines("bad", "rw") + // alerts: refused key, then a good one
		keys(enter) // start now
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, "", f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	screen := out.String()
	for _, want := range []string{
		"1/6 · Install folder", "Type the full path, starting with /", "✓ Installed in " + base,
		"2/6 · Internxt account", "login OK",
		"3/6 · Backup password", "      PW26CHARSPW26CHARSPW26CHAR\n", "That is not the same password", "✓ Backup password saved",
		"4/6 · What to back up", "/does/not/exist does not exist", "overlaps " + photos, "/etc holds the system",
		"✓ " + docs + ": copied from a snapshot", "· " + photos + ": copied while in use (no snapshot: snapshot " + photos,
		"these will NOT be backed up:\n    " + other + "\n",
		"✓ Apps gallery: paused for a few seconds while the snapshot is taken", "Apps web keep their data in " + photos, "✓ Apps web: stopped while this folder is backed up",
		"5/6 · Alerts", "API key was refused", "✓ Alerts created",
		"6/6 · Finish", "✓ Settings saved", "All set.", filepath.Join(base, "bin", "internxt-offsite") + " status",
	} {
		if !strings.Contains(screen, want) {
			t.Errorf("screen lacks %q:\n%s", want, screen)
		}
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	want := []config.Set{
		{Name: "docs", Repo: "crit", Order: 1, Paths: []string{docs}, Snapshot: "btrfs", HookTimeout: config.DefaultHookTimeout, PreHook: "etc/hooks/docs-pre.sh", PostHook: "etc/hooks/docs-post.sh"},
		{Name: "my-photos", Repo: "main", Order: 2, Paths: []string{photos}, HookTimeout: config.DefaultHookTimeout, PreHook: "etc/hooks/my-photos-pre.sh", PostHook: "etc/hooks/my-photos-post.sh"},
	}
	if !slices.EqualFunc(c.Sets, want, func(a, b config.Set) bool {
		return a.Name == b.Name && a.Repo == b.Repo && a.Order == b.Order && slices.Equal(a.Paths, b.Paths) && a.Snapshot == b.Snapshot &&
			a.HookTimeout == b.HookTimeout && a.PreHook == b.PreHook && a.PostHook == b.PostHook
	}) {
		t.Errorf("sets = %+v", c.Sets)
	}
	if !slices.Equal(c.General.DriftRoots, []string{root}) || !slices.Equal(c.General.DriftIgnore, []string{other}) {
		t.Errorf("drift roots %v, ignore %v", c.General.DriftRoots, c.General.DriftIgnore)
	}
	for name, data := range map[string]string{
		"docs-pre.sh":       "#!/bin/sh\n# written by internxt-offsite setup\nset -e\ndocker compose -p gallery stop\n",
		"docs-post.sh":      "#!/bin/sh\n# written by internxt-offsite setup\nrc=0\ndocker compose -p gallery start || rc=1\nexit $rc\n",
		"my-photos-pre.sh":  "#!/bin/sh\n# written by internxt-offsite setup\nset -e\ndocker compose -p web stop\n",
		"my-photos-post.sh": "#!/bin/sh\n# written by internxt-offsite setup\nrc=0\ndocker compose -p web start || rc=1\nexit $rc\n",
	} {
		p := filepath.Join(base, "etc", "hooks", name)
		b, err := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if err != nil || string(b) != data || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %q %v %v", name, b, fi.Mode(), err)
		}
	}
	if c.Notify.Type != "healthchecks" || c.Notify.URLFile != "secrets/hc.url" {
		t.Errorf("notify = %+v", c.Notify)
	}
	for name, data := range map[string]string{"restic.pw": "PW26CHARSPW26CHARSPW26CHAR\n", "hc.key": "rw\n", "hc.url": "daily https://hc-ping.com/d\nseed https://hc-ping.com/s\n"} {
		p := filepath.Join(base, "secrets", name)
		b, err := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if err != nil || string(b) != data || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %q %v %v", name, b, fi.Mode(), err)
		}
	}

	// again, from the installed binary: every step is done; keep the folders, do not start
	out.Reset()
	if err := Setup(context.Background(), strings.NewReader(keys(enter, down, enter)), &out, base, f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{"✓ Signed in to Internxt", "✓ Backup password already set", "Backed up now:\n    " + docs + "\n    " + photos + "\n", "✓ Alerts already set"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("second screen lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "folder>") || f.installs != 2 || !slices.Equal(f.start, []bool{true, false}) {
		t.Errorf("installs %d, start %v:\n%s", f.installs, f.start, out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(base, "secrets", "restic.pw")); string(b) != "PW26CHARSPW26CHARSPW26CHAR\n" {
		t.Errorf("restic.pw changed: %q", b)
	}
}

func TestSetupSkipAlerts(t *testing.T) {
	fixPassword(t, "X")
	dir := t.TempDir()
	base, data := filepath.Join(dir, "base"), filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeSetup{}
	in := lines("me@example.com", "hunter2", "", "X", data, "") +
		lines("") + keys(enter) + // blank key: "No, go back"
		lines("") + keys(down, enter) + // blank again: "Yes, skip alerts"
		keys(down, enter) // do not start
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, base, f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if err != nil || c.Notify.Type != "none" || len(c.Sets) != 1 || c.Sets[0].Repo != "main" || len(c.Repos) != 1 {
		t.Fatalf("config %+v: %v\n%s", c, err, out.String())
	}
	if strings.Count(out.String(), "Skip them?") != 2 || strings.Contains(out.String(), "Mark the most important") {
		t.Errorf("screen:\n%s", out.String())
	}
}

func TestSetupStopsWhenLoginFails(t *testing.T) {
	f := &fakeSetup{}
	d := f.deps(t)
	d.Launch = func(string, string, string, ...string) error {
		return errors.New("login failed: Wrong login credentials (status 401)")
	}
	in := lines("me@example.com", "bad", "") + keys(down, enter) // Stop setup
	var out strings.Builder
	err := Setup(context.Background(), strings.NewReader(in), &out, filepath.Join(t.TempDir(), "base"), d)
	if !errors.Is(err, errStopped) || !strings.Contains(out.String(), "Internxt refused the email, password or 2FA code") {
		t.Fatalf("err %v:\n%s", err, out.String())
	}
}

func TestSetName(t *testing.T) {
	taken := map[string]bool{}
	for _, c := range []struct{ p, want string }{
		{"/a/My Photos", "my-photos"}, {"/b/my_photos", "my-photos-2"}, {"/c/__", "folder"}, {"/d/seed-complete", "seed-complete-folder"}, {"/e/Ñandú", "and"},
	} {
		if got := setName(c.p, taken); got != c.want {
			t.Errorf("setName(%q) = %q, want %q", c.p, got, c.want)
		}
	}
}

func TestSetupAppsKeptRunning(t *testing.T) {
	fixPassword(t, "X")
	dir := t.TempDir()
	base, data := filepath.Join(dir, "base"), filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeSetup{apps: []App{{"web", []string{filepath.Join(data, "compose.yaml")}}}}
	in := lines("me@example.com", "hunter2", "", "X", data, "") +
		keys(down, enter) + // no snapshot: keep web running
		lines("rw") + keys(enter)
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, base, f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if err != nil || c.Sets[0].PreHook != "" || c.Sets[0].PostHook != "" {
		t.Fatalf("config %+v: %v\n%s", c, err, out.String())
	}
	if _, err := os.Stat(filepath.Join(base, "etc", "hooks")); err == nil {
		t.Error("hooks written for apps kept running")
	}
}

func TestSetupMovedBase(t *testing.T) {
	dir := t.TempDir()
	old, base, data := filepath.Join(dir, "old"), filepath.Join(dir, "new"), filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fakeSetup{}
	d := f.deps(t)
	if err := d.Install(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, base); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"restic.pw", "hc.url"} {
		data := "x\n"
		if s == "hc.url" {
			data = "daily https://hc-ping.com/d\n"
		}
		if err := os.WriteFile(filepath.Join(base, "secrets", s), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	in := lines("me@example.com", "hunter2", "", data, "") +
		lines("") + // alerts made by hand: Enter keeps them
		keys(down, enter)
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, base, d); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if err != nil || c.General.BaseDir != base || !strings.Contains(out.String(), "named "+old+" as the install folder; now "+base) ||
		!strings.Contains(out.String(), "the slugs ixo-* are updated") || !strings.Contains(out.String(), "✓ Alerts kept as they are") || c.Notify.Type != "healthchecks" {
		t.Fatalf("config %+v: %v\n%s", c, err, out.String())
	}

	// again, with the API key: the alerts are recreated and the key kept
	out.Reset()
	if err := Setup(context.Background(), strings.NewReader(keys(enter)+lines("rw")+keys(down, enter)), &out, base, d); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	key, _ := os.ReadFile(filepath.Join(base, "secrets", "hc.key"))
	urls, _ := os.ReadFile(filepath.Join(base, "secrets", "hc.url"))
	if string(key) != "rw\n" || string(urls) != "daily https://hc-ping.com/d\nseed https://hc-ping.com/s\n" || !strings.Contains(out.String(), "✓ Alerts created") {
		t.Fatalf("key %q, urls %q:\n%s", key, urls, out.String())
	}
}
