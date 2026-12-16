package wizard

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/notify"
)

// fakeSetup is Deps for a base under a temp dir: Install lays it out with a
// starter config and an rclone that lists, the login writes the conf, Btrfs
// accepts the paths in snap, and Alerts accepts the key "rw".
type fakeSetup struct {
	snap     []string
	apps     []App
	installs int
	finishes int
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
			c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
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
		Finish: func(_ context.Context, c *config.Config, _ io.Writer) error {
			if err := c.Validate(); err != nil {
				t.Errorf("Finish got an invalid config: %v", err)
			}
			f.finishes++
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

	in := lines("relative", root, "/srv/a%b", base, // base: refused three times, then taken
		"me@example.com", "hunter2", "123456") + // first login
		keys(enter) + // no earlier backups: a new password
		lines("nope", "PW26CHARSPW26CHARSPW26CHAR", // the password pasted back
			"/does/not/exist", photos, filepath.Join(photos, "2024"), "/etc", docs, "") + // folders
		keys(down, enter, down, enter) + // mark docs as important, Continue
		keys(enter) + // web in photos, which has no snapshot: stop it
		keys(enter) + // the rest of data/ is not backed up: yes
		lines("bad", "rw") // alerts: refused key, then a good one
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, "", f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	screen := out.String()
	for _, want := range []string{
		"1/6 · Install folder", "Type the full path, starting with /", root + " already holds other files", "Use only letters, digits", "✓ Installed in " + base,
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
	hook := "#!/bin/sh\n# written by internxt-offsite setup\nst=$(dirname \"$0\")/../../state\n"
	docsPre := hook + "set -e\n" +
		`[ -s "$st/hook-docs-gallery.running" ] || docker compose -p gallery ps --services --status running > "$st/hook-docs-gallery.running"` + "\ndocker compose -p gallery stop\n"
	docsPost := hook + "rc=0\n" + `svc=$(cat "$st/hook-docs-gallery.running" 2>/dev/null) || svc=` + "\n" +
		`if [ -z "$svc" ] || docker compose -p gallery start $svc; then rm -f "$st/hook-docs-gallery.running"; else rc=1; fi` + "\nexit $rc\n"
	web := strings.NewReplacer("docs-gallery", "my-photos-web", "-p gallery", "-p web")
	for name, data := range map[string]string{
		"docs-pre.sh": docsPre, "docs-post.sh": docsPost,
		"my-photos-pre.sh": web.Replace(docsPre), "my-photos-post.sh": web.Replace(docsPost),
	} {
		p := filepath.Join(base, "etc", "hooks", name)
		b, err := os.ReadFile(p)
		fi, _ := os.Stat(p)
		if err != nil || string(b) != data || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %q %v %v", name, b, fi.Mode(), err)
		}
	}
	// the hooks themselves, with a docker that logs, lists bin/running and fails start with bin/down:
	// post starts only what pre found running, and keeps a list it could not start for the next pre
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(`#!/bin/sh
d=$(dirname "$0")
echo "$*" >> "$d/log"
case "$*" in *" ps "*) cat "$d/running";; *start*) [ ! -e "$d/down" ];; esac
`), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(base, "state", "hook-docs-gallery.running")
	hooks := func(running string, down bool, want string, kept bool) {
		t.Helper()
		_ = os.Remove(filepath.Join(bin, "log"))
		_ = os.Remove(filepath.Join(bin, "down"))
		if err := os.WriteFile(filepath.Join(bin, "running"), []byte(running), 0o600); err != nil {
			t.Fatal(err)
		}
		if down {
			if err := os.WriteFile(filepath.Join(bin, "down"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, h := range []string{"docs-pre.sh", "docs-post.sh"} {
			cmd := exec.Command(filepath.Join(base, "etc", "hooks", h)) //nolint:gosec // the hook just written
			cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
			b, err := cmd.CombinedOutput()
			if (err != nil) != (down && h == "docs-post.sh") {
				t.Fatalf("%s: %v %s", h, err, b)
			}
		}
		_, err := os.Stat(list)
		if b, _ := os.ReadFile(filepath.Join(bin, "log")); string(b) != want || (err == nil) != kept {
			t.Errorf("docker calls %q, list kept %v; want %q, %v", b, err == nil, want, kept)
		}
	}
	ps, stop := "compose -p gallery ps --services --status running\n", "compose -p gallery stop\n"
	hooks("app\ndb\n", false, ps+stop+"compose -p gallery start app db\n", false)
	hooks("\n", false, ps+stop, false)                                   // stopped on purpose: stays stopped
	hooks("app\n", true, ps+stop+"compose -p gallery start app\n", true) // start failed: the list stays
	hooks("", false, stop+"compose -p gallery start app\n", false)       // and the next pre keeps it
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

	// again, from the installed binary: every step is done; keep the folders
	out.Reset()
	if err := Setup(context.Background(), strings.NewReader(keys(enter)), &out, base, f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{"✓ Signed in to Internxt", "✓ Backup password already set", "Backed up now:\n    " + docs + "\n    " + photos + "\n", "✓ Alerts already set"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("second screen lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "folder>") || f.installs != 2 || f.finishes != 2 {
		t.Errorf("installs %d, finishes %d:\n%s", f.installs, f.finishes, out.String())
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
	in := lines("me@example.com", "hunter2", "") +
		keys(down, enter) + lines("", "old pw", "typo", "old pw", "old pw") + // earlier backups: their password twice, blank refused
		lines(data, "") +
		lines("") + keys(enter) + // blank key: "No, go back"
		lines("") + keys(down, enter) // blank again: "Yes, skip alerts"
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
	if b, _ := os.ReadFile(filepath.Join(base, "secrets", "restic.pw")); string(b) != "old pw\n" || !strings.Contains(out.String(), "If the last step says it is wrong, delete") {
		t.Errorf("restic.pw %q:\n%s", b, out.String())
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
	in := lines("me@example.com", "hunter2", "") + keys(enter) + lines("X", data, "") +
		keys(down, enter) + // no snapshot: keep web running
		lines("rw")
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
		lines("") // alerts made by hand: Enter keeps them
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, base, d); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if err != nil || c.General.BaseDir != base || !strings.Contains(out.String(), "named "+old+" as the install folder; now "+base) ||
		!strings.Contains(out.String(), "the slugs ixo-* are updated") || !strings.Contains(out.String(), "✓ Alerts kept as they are") || c.Notify.Type != "healthchecks" {
		t.Fatalf("config %+v: %v\n%s", c, err, out.String())
	}

	// again, with the API key: the alerts are recreated and the key kept; a grace mark goes
	if err := os.MkdirAll(filepath.Join(base, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, notify.GraceMark), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := Setup(context.Background(), strings.NewReader(keys(enter)+lines("rw")), &out, base, d); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	key, _ := os.ReadFile(filepath.Join(base, "secrets", "hc.key"))
	urls, _ := os.ReadFile(filepath.Join(base, "secrets", "hc.url"))
	_, merr := os.Stat(filepath.Join(base, notify.GraceMark))
	if string(key) != "rw\n" || string(urls) != "daily https://hc-ping.com/d\nseed https://hc-ping.com/s\n" || !strings.Contains(out.String(), "✓ Alerts created") || merr == nil {
		t.Fatalf("key %q, urls %q:\n%s", key, urls, out.String())
	}
}

func TestOtherFiles(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if otherFiles(dir) || otherFiles(filepath.Dir(exe)) && len(must(os.ReadDir(filepath.Dir(exe)))) == 1 {
		t.Fatal("an empty folder, or one with only this program, holds other files")
	}
	if err := os.Mkdir(filepath.Join(dir, "lost+found"), 0o700); err != nil {
		t.Fatal(err)
	}
	if otherFiles(dir) {
		t.Fatal("lost+found is another file")
	}
	if err := os.WriteFile(filepath.Join(dir, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if !otherFiles(dir) {
		t.Fatal("x is not another file")
	}
	if err := os.MkdirAll(filepath.Join(dir, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if otherFiles(dir) {
		t.Fatal("an earlier install holds other files")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// Choosing the folders again leaves the sets that go only to the disk as they are.
func TestBuildSetsKeepsDiskOnly(t *testing.T) {
	media := config.Set{Name: "media", Order: 9, Paths: []string{"/srv/media"}, HookTimeout: config.DefaultHookTimeout}
	w := newWiz(strings.NewReader(""), io.Discard)
	w.c = &config.Config{Sets: []config.Set{media, {Name: "old", Repo: "main"}}}
	f := &fakeSetup{}
	if err := w.buildSets(context.Background(), []string{"/srv/docs"}, []bool{false}, f.deps(t)); err != nil {
		t.Fatal(err)
	}
	if len(w.c.Sets) != 2 || w.c.Sets[0].Name != "docs" || !reflect.DeepEqual(w.c.Sets[1], media) {
		t.Errorf("sets %+v", w.c.Sets)
	}
}
