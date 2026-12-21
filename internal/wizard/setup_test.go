package wizard

import (
	"context"
	"errors"
	"io"
	"io/fs"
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

const (
	oldURLs = "daily https://hc-ping.com/by-hand\n"
	newURLs = "daily https://hc-ping.com/d\nseed https://hc-ping.com/s\n"
	apiKey  = "rw-key"
)

// fakeSetup is Deps that records its calls: Install lays out a base with a
// starter config and an rclone that lists, the login writes the conf, and
// Btrfs accepts the paths in snap.
type fakeSetup struct {
	snap     []string
	apps     []App
	bases    []string // installed
	logins   int
	finished []*config.Config
}

func (f *fakeSetup) deps(t *testing.T) Deps {
	return Deps{
		Install: func(base string) error {
			f.bases = append(f.bases, base)
			writeFile(t, filepath.Join(base, "bin", "rclone"), "#!/bin/sh\nexit 0\n", 0o700)
			if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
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
			f.logins++
			return os.WriteFile(conf, []byte(internxtConf), 0o600)
		},
		Btrfs: func(_ context.Context, _ string, paths []string) error {
			if slices.Contains(f.snap, paths[0]) {
				return nil
			}
			return errors.New("not btrfs")
		},
		Apps:   func(context.Context) ([]App, error) { return f.apps, nil },
		Alerts: createAlerts,
		Finish: func(_ context.Context, c *config.Config, _ io.Writer) error {
			f.finished = append(f.finished, c)
			return c.Validate()
		},
	}
}

func createAlerts(_ context.Context, key string) ([]byte, error) {
	if key != apiKey {
		return nil, errors.New("refused")
	}
	return []byte(newURLs), nil
}

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// wantSecret checks a file's content and that only its owner reads it; "" wants no file.
func wantSecret(t *testing.T, path, want string) {
	t.Helper()
	fi, err := os.Stat(path)
	if want == "" {
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s exists: %v", path, err)
		}
		return
	}
	if err != nil {
		t.Error(err)
		return
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != want || fi.Mode().Perm() != 0o600 {
		t.Errorf("%s = %q %v, %v; want %q 0600", path, b, fi.Mode(), err, want)
	}
}

func fixPassword(t *testing.T, pw string) {
	t.Helper()
	old := newPassword
	newPassword = func() string { return pw }
	t.Cleanup(func() { newPassword = old })
}

// step runs one step of setup with in typed; it fails when some of in was not asked for.
func step(t *testing.T, base, in string, do func(w *wiz) error) (screen string, c *config.Config, err error) {
	t.Helper()
	var out strings.Builder
	w := newWiz(strings.NewReader(in), &out)
	w.c = config.Default()
	w.c.General.BaseDir = base
	err = func() (err error) {
		defer catch(&err)
		return do(w)
	}()
	if rest, _ := io.ReadAll(w.in); len(rest) > 0 {
		t.Errorf("not asked: %q", rest)
	}
	return out.String(), w.c, err
}

func TestSetupFromNothingAndAgain(t *testing.T) {
	fixPassword(t, "NEW-PASSWORD")
	dir := t.TempDir()
	base, root := filepath.Join(dir, "base"), filepath.Join(dir, "data")
	photos, docs, other := filepath.Join(root, "My Photos"), filepath.Join(root, "docs"), filepath.Join(root, "other")
	for _, d := range []string{filepath.Join(photos, "2024"), docs, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakeSetup{snap: []string{docs}, apps: []App{
		{"gallery", []string{filepath.Join(docs, "gallery", "compose.yaml")}},
		{"web", []string{filepath.Join(photos, "web", "compose.yaml")}},
	}}
	in := lines("relative", root, "/srv/a%b", base, // base: refused three times
		"me@example.com", "hunter2", "123456") +
		keys(enter) + lines("NEW-PASSWORD") +
		lines("/does/not/exist", photos, filepath.Join(photos, "2024"), "/etc", base, docs, "") + // only photos and docs are taken
		keys(down, enter, down, enter) + // docs is important, continue
		keys(enter) + // photos has no snapshot: stop web meanwhile
		keys(enter) + // other is not backed up: right
		lines(apiKey)
	var out strings.Builder
	if err := Setup(context.Background(), strings.NewReader(in), &out, "", f.deps(t)); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "hunter2") {
		t.Errorf("the login's password reached the screen:\n%s", out.String())
	}

	cfg := filepath.Join(base, "etc", "config.toml")
	c, err := config.Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := []config.Set{
		{Name: "docs", Repo: "crit", Order: 1, Paths: []string{docs}, Snapshot: "btrfs", HookTimeout: config.DefaultHookTimeout, PreHook: "etc/hooks/docs-pre.sh", PostHook: "etc/hooks/docs-post.sh"},
		{Name: "my-photos", Repo: "main", Order: 2, Paths: []string{photos}, HookTimeout: config.DefaultHookTimeout, PreHook: "etc/hooks/my-photos-pre.sh", PostHook: "etc/hooks/my-photos-post.sh"},
	}
	if !reflect.DeepEqual(c.Sets, want) {
		t.Errorf("sets = %+v\nwant %+v", c.Sets, want)
	}
	if !slices.Equal(c.General.DriftRoots, []string{root}) || !slices.Equal(c.General.DriftIgnore, []string{other}) {
		t.Errorf("monitored %v, unmonitored %v", c.General.DriftRoots, c.General.DriftIgnore)
	}
	pw := filepath.Join(base, "secrets", "restic.pw")
	wantSecret(t, pw, "NEW-PASSWORD\n")
	before, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// again, from the installed binary: it asks only whether to keep the folders, and changes nothing
	fixPassword(t, "ANOTHER")
	if err := Setup(context.Background(), strings.NewReader(enter), io.Discard, base, f.deps(t)); err != nil {
		t.Fatal(err)
	}
	if after, err := os.ReadFile(cfg); err != nil || string(after) != string(before) {
		t.Errorf("the second setup changed the config: %v\n%s", err, after)
	}
	wantSecret(t, pw, "NEW-PASSWORD\n")
	if !slices.Equal(f.bases, []string{base, base}) || f.logins != 1 || len(f.finished) != 2 {
		t.Errorf("installed in %q, %d logins, finished %d times", f.bases, f.logins, len(f.finished))
	}
}

func TestSetupStopsWhenLoginFails(t *testing.T) {
	f := &fakeSetup{}
	d := f.deps(t)
	d.Launch = func(string, string, string, ...string) error { return errors.New("refused") }
	base := filepath.Join(t.TempDir(), "base")
	in := lines("me@example.com", "bad", "") + keys(down, enter) // stop
	if err := Setup(context.Background(), strings.NewReader(in), io.Discard, base, d); !errors.Is(err, errStopped) {
		t.Fatalf("Setup() = %v, want errStopped", err)
	}
	wantSecret(t, filepath.Join(base, "secrets", "restic.pw"), "")
	if len(f.finished) != 0 {
		t.Error("setup finished without a login")
	}
}

func TestSetupFollowsAMovedInstallFolder(t *testing.T) {
	fixPassword(t, "X")
	dir := t.TempDir()
	old, base, data := filepath.Join(dir, "old"), filepath.Join(dir, "new"), filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	d := (&fakeSetup{}).deps(t)
	if err := d.Install(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, base); err != nil {
		t.Fatal(err)
	}
	in := lines("me@example.com", "hunter2", "") + keys(enter) + lines("X", data, "", apiKey)
	if err := Setup(context.Background(), strings.NewReader(in), io.Discard, base, d); err != nil {
		t.Fatal(err)
	}
	if c, err := config.Load(filepath.Join(base, "etc", "config.toml")); err != nil || c.General.BaseDir != base {
		t.Errorf("base_dir = %q, %v; want %q", c.General.BaseDir, err, base)
	}
}

// Without the password the backups are lost, so it is kept only once typed twice or pasted back.
func TestBackupPasswordIsKeptOnlyOnceConfirmed(t *testing.T) {
	fixPassword(t, "NEW-PASSWORD")
	for _, tt := range []struct {
		name, in string
		want     string // restic.pw
		wantErr  error
	}{
		{"new, pasted back at the second try", enter + lines("nope", "NEW-PASSWORD"), "NEW-PASSWORD\n", nil},
		{"new, never pasted back", enter + lines("nope", ""), "", errEOF},
		{"from an earlier install, with a typo", down + enter + lines("", "old pw", "typo", "old pw", "old pw"), "old pw\n", nil},
		{"from an earlier install, typed once", down + enter + lines("old pw"), "", errEOF},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			screen, _, err := step(t, base, tt.in, func(w *wiz) error { return w.resticPassword(base) })
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("resticPassword() = %v, want %v", err, tt.wantErr)
			}
			wantSecret(t, filepath.Join(base, "secrets", "restic.pw"), tt.want)
			if isNew := strings.HasPrefix(tt.in, enter); strings.Contains(screen, "NEW-PASSWORD") != isNew || strings.Contains(screen, "old pw") {
				t.Errorf("only a new password is shown, to be saved:\n%s", screen)
			}
		})
	}
}

func TestSetupAlerts(t *testing.T) {
	const byHand, withKey = 1, 2
	hc := config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	for _, tt := range []struct {
		name      string
		before    int
		in        string
		want      config.Notify
		urls, key string
	}{
		{"a refused key is asked again", 0, lines("bad", apiKey), hc, newURLs, apiKey + "\n"},
		{"skipping them, on second thoughts no", 0, enter + enter + lines(apiKey), hc, newURLs, apiKey + "\n"},
		{"skipped", 0, enter + down + enter, config.Notify{Type: "none"}, "", ""},
		{"made by hand and kept", byHand, enter, hc, oldURLs, ""},
		{"made by hand and created again", byHand, lines(apiKey), hc, newURLs, apiKey + "\n"},
		{"already set", withKey, "", hc, oldURLs, "old-key\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			url, key, mark := filepath.Join(base, "secrets", "hc.url"), filepath.Join(base, notify.KeyFile), filepath.Join(base, notify.GraceMark)
			writeFile(t, mark, "", 0o600)
			if tt.before >= byHand {
				writeFile(t, url, oldURLs, 0o600)
			}
			if tt.before == withKey {
				writeFile(t, key, "old-key\n", 0o600)
			}
			screen, c, err := step(t, base, tt.in, func(w *wiz) error {
				w.c.Notify = hc
				return w.alerts(context.Background(), base, createAlerts)
			})
			if err != nil || c.Notify != tt.want {
				t.Errorf("alerts = %+v, %v; want %+v", c.Notify, err, tt.want)
			}
			wantSecret(t, url, tt.urls)
			wantSecret(t, key, tt.key)
			// new checks have the seed's grace again: the mark that it was lowered goes
			if _, err := os.Stat(mark); errors.Is(err, fs.ErrNotExist) != (tt.urls == newURLs) {
				t.Errorf("grace mark: %v", err)
			}
			if strings.Contains(screen, "hc-ping.com") || strings.Contains(screen, apiKey) {
				t.Errorf("a secret reached the screen:\n%s", screen)
			}
		})
	}
}

func TestAppsInTakesOnlyThoseWithAComposeFileInside(t *testing.T) {
	apps := []App{
		{"gallery", []string{"/data/docs/gallery/compose.yaml", "/data/docs/gallery/override.yaml"}},
		{"elsewhere", []string{"/data/docs-old/compose.yaml"}},
		{"$(rm) x", []string{"/data/docs/compose.yaml"}}, // names go into a script run as root
	}
	if got := appsIn(apps, "/data/docs"); !slices.Equal(got, []string{"gallery"}) {
		t.Errorf("appsIn = %q", got)
	}
}

func TestAppsWithoutASnapshotStopOnlyIfTheOwnerAgrees(t *testing.T) {
	for answer, agreed := range map[string]bool{enter: true, down + enter: false} {
		base := t.TempDir()
		s := config.Set{Name: "docs", Paths: []string{"/data/docs"}}
		if _, _, err := step(t, base, answer, func(w *wiz) error { return w.appHooks(&s, []string{"web"}) }); err != nil {
			t.Fatal(err)
		}
		_, err := os.Stat(filepath.Join(base, "etc", "hooks"))
		if (s.PreHook != "") != agreed || (s.PostHook != "") != agreed || (err == nil) != agreed {
			t.Errorf("agreed %v: hooks %q and %q, %v", agreed, s.PreHook, s.PostHook, err)
		}
	}
}

// fakeDocker keeps each project's running services in <dir>/<project>.running; start fails while <dir>/down exists.
const fakeDocker = `#!/bin/sh
d=$(dirname "$0")
run="$d/$3.running"
case "$*" in
"compose -p "*" ps --services --status running") cat "$run";;
"compose -p "*" stop") : > "$run";;
"compose -p "*" start "*) [ ! -e "$d/down" ] && shift 4 && echo "$*" > "$run";;
*) exit 9;;
esac
`

func TestAppHooksStartAgainOnlyWhatWasRunning(t *testing.T) {
	base, bin := t.TempDir(), t.TempDir()
	s := config.Set{Name: "docs", Snapshot: "btrfs"}
	if _, _, err := step(t, base, "", func(w *wiz) error { return w.appHooks(&s, []string{"gallery", "idle"}) }); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(bin, "docker"), fakeDocker, 0o700)
	writeFile(t, filepath.Join(bin, "gallery.running"), "app db\n", 0o600)
	writeFile(t, filepath.Join(bin, "idle.running"), "", 0o600)
	if err := os.Mkdir(filepath.Join(base, "state"), 0o700); err != nil {
		t.Fatal(err)
	}
	hook := func(name string) error {
		t.Helper()
		p := filepath.Join(base, name)
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o700 {
			t.Fatalf("%s: %v, %v; want 0700", name, fi, err)
		}
		cmd := exec.Command(p) //nolint:gosec // the hook just written
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		return cmd.Run()
	}
	running := func(when, gallery string) {
		t.Helper()
		for app, want := range map[string]string{"gallery": gallery, "idle": ""} {
			if b, err := os.ReadFile(filepath.Join(bin, app+".running")); err != nil || strings.TrimSpace(string(b)) != want {
				t.Errorf("%s: %s runs %q, %v; want %q", when, app, b, err, want)
			}
		}
	}

	if err := hook(s.PreHook); err != nil {
		t.Fatal(err)
	}
	running("during the backup", "")

	writeFile(t, filepath.Join(bin, "down"), "", 0o600)
	if err := hook(s.PostHook); err == nil {
		t.Error("post hid that an app did not start")
	}
	if err := os.Remove(filepath.Join(bin, "down")); err != nil {
		t.Fatal(err)
	}

	// the next backup finds the app stopped, and still knows it has to run
	if err := errors.Join(hook(s.PreHook), hook(s.PostHook)); err != nil {
		t.Fatal(err)
	}
	running("after the next backup", "app db")

	writeFile(t, filepath.Join(bin, "gallery.running"), "", 0o600) // stopped on purpose
	if err := errors.Join(hook(s.PreHook), hook(s.PostHook)); err != nil {
		t.Fatal(err)
	}
	running("once stopped on purpose", "")
}

// Set names are snapshot tags: valid, unique, and none of the tool's own.
func TestSetNamesAreValidAndUnique(t *testing.T) {
	taken := map[string]bool{}
	if got := setName("/a/My Photos", taken); got != "my-photos" {
		t.Errorf("setName = %q", got)
	}
	for _, p := range []string{"/b/my_photos", "/c/__", "/d/" + config.ReservedTags[0], "/e/Ñandú"} {
		n := len(taken)
		if got := setName(p, taken); !config.NameRE.MatchString(got) || slices.Contains(config.ReservedTags, got) || len(taken) != n+1 {
			t.Errorf("setName(%q) = %q among %v", p, got, taken)
		}
	}
}

// install sets the folder's owner and mode, so a folder in use must be told from a free one.
func TestOtherFiles(t *testing.T) {
	for _, tt := range []struct {
		name  string
		files []string
		want  bool
	}{
		{"empty", nil, false},
		{"a new file system", []string{"lost+found/x"}, false},
		{"a share", []string{"lost+found/x", "photo.jpg"}, true},
		{"an earlier install", []string{"etc/config.toml", "photo.jpg"}, false},
	} {
		dir := t.TempDir()
		for _, f := range tt.files {
			writeFile(t, filepath.Join(dir, f), "", 0o600)
		}
		if got := otherFiles(dir); got != tt.want {
			t.Errorf("%s: otherFiles = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Choosing the folders again leaves the sets that go only to the disk as they are.
func TestBuildSetsKeepsDiskOnly(t *testing.T) {
	media := config.Set{Name: "media", Order: 9, Paths: []string{"/srv/media"}, HookTimeout: config.DefaultHookTimeout}
	_, c, err := step(t, t.TempDir(), "", func(w *wiz) error {
		w.c.Sets = []config.Set{media, {Name: "old", Repo: "main"}}
		return w.buildSets(context.Background(), []string{"/srv/docs"}, []bool{false}, (&fakeSetup{}).deps(t))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Sets) != 2 || c.Sets[0].Name != "docs" || !reflect.DeepEqual(c.Sets[1], media) {
		t.Errorf("sets %+v", c.Sets)
	}
}
