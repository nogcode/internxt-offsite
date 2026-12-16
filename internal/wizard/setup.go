package wizard

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// DefaultBase is the install folder setup offers.
const DefaultBase = "/srv/internxt-offsite"

// Deps is what setup needs from the rest of the tool; cmd passes the real ones.
type Deps struct {
	Install func(base string) error                                // lays out base; idempotent
	Launch  func(rclone, conf, stdin string, args ...string) error // runs rclone for the login (Rclone)
	Remote  func(*config.Config) *transport.Remote                 // the Internxt remote; nil: transport.NewRemote
	Btrfs   func(ctx context.Context, set string, paths []string) error
	Apps    func(ctx context.Context) ([]App, error)                         // running docker compose projects; none without docker
	Alerts  func(ctx context.Context, key string) ([]byte, error)            // notify.CreateChecks
	Finish  func(ctx context.Context, c *config.Config, out io.Writer) error // repos, checks, schedule
}

// newPassword makes the restic password: 26 base32 characters, 130 bits; tests fix it.
var newPassword = rand.Text

// App is a running docker compose project and its compose files.
type App struct {
	Name  string
	Files []string
}

var errStopped = errors.New("setup stopped; run it again to go on where it stopped")

const steps = 6

// Setup takes a new install from nothing to scheduled backups in six screens.
// A step already done shows ✓ and is skipped, so running it again fixes what is
// missing. base is "" when this binary is not installed yet: it asks where.
func Setup(ctx context.Context, in io.Reader, out io.Writer, base string, d Deps) (err error) {
	w := newWiz(in, out)
	w.launch, w.mkRemote = d.Launch, d.Remote
	defer catch(&err)
	fmt.Fprintln(out, "internxt-offsite setup · Ctrl-C stops it at any time; run it again to go on")

	w.step(1, "Install folder")
	if base == "" {
		base = w.askBase()
	}
	fmt.Fprintln(out, "  installing...")
	if err := d.Install(base); err != nil {
		return err
	}
	w.done("Installed in " + base)
	path := filepath.Join(base, "etc", "config.toml")
	c, err := config.Load(path)
	if c == nil {
		return err
	}
	if c.General.BaseDir != base { // the folder was moved or copied
		fmt.Fprintf(out, "  · The settings named %s as the install folder; now %s\n", c.General.BaseDir, base)
		c.General.BaseDir = base
	}
	w.c = c

	w.step(2, "Internxt account")
	if w.signedIn(ctx) {
		w.done("Signed in to Internxt")
	} else {
		fmt.Fprintln(out, "  Sign in with your Internxt account.")
		for !w.login() {
			if w.pick("Sign-in did not work", []string{"Try again", "Stop setup"}, 0) != 0 {
				return errStopped
			}
		}
	}

	w.step(3, "Backup password")
	if err := w.resticPassword(base); err != nil {
		return err
	}

	w.step(4, "What to back up")
	if !w.keepFolders() {
		if err := w.chooseFolders(ctx, d); err != nil {
			return err
		}
	}

	w.step(5, "Alerts")
	if err := w.alerts(ctx, base, d.Alerts); err != nil {
		return err
	}

	w.step(6, "Finish")
	if err := c.Validate(); err != nil {
		return fmt.Errorf("settings not saved:\n%w", err)
	}
	if err := config.Write(path, c); err != nil {
		return err
	}
	w.done("Settings saved")
	if err := d.Finish(ctx, c, out); err != nil {
		return err
	}
	bin := filepath.Join(base, "bin", "internxt-offsite")
	fmt.Fprintf(out, `
All set. Backups now run on their own every night.
  See how they are going:  %[1]s status
  Change a setting:        %[1]s config
  Fix or change the setup: %[1]s setup
`, bin)
	return nil
}

// catch turns the abort that unwinds the prompts into the returned error.
func catch(err *error) {
	if r := recover(); r != nil {
		a, ok := r.(abort)
		if !ok {
			panic(r)
		}
		*err = a.err
	}
}

func (w *wiz) step(n int, title string) { fmt.Fprintf(w.out, "\n%d/%d · %s\n", n, steps, title) }

func (w *wiz) done(msg string) { fmt.Fprintf(w.out, "  ✓ %s\n", msg) }

// otherFiles reports whether dir holds files of something else than an earlier
// install, this program as downloaded, or a new file system's lost+found.
func otherFiles(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "etc", "config.toml")); err == nil {
		return false
	}
	ents, _ := os.ReadDir(dir) // a folder that cannot be read: install says why
	exe, _ := os.Executable()
	return slices.ContainsFunc(ents, func(e fs.DirEntry) bool {
		return e.Name() != "lost+found" && filepath.Join(dir, e.Name()) != exe
	})
}

// basePath is what the tick line in the crontab can hold unquoted.
var basePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// askBase takes a new or empty folder, or an earlier install: install sets
// the folder's owner and mode, which must not happen to /tmp or a share.
func (w *wiz) askBase() string {
	fmt.Fprintln(w.out, "  Where should the program keep its files? Outside any shared folder.")
	for {
		b := w.line("folder", DefaultBase)
		if !filepath.IsAbs(b) || filepath.Clean(b) == "/" {
			fmt.Fprintln(w.out, "  Type the full path, starting with /")
			continue
		}
		b = filepath.Clean(b)
		if !basePath.MatchString(b) {
			fmt.Fprintln(w.out, "  Use only letters, digits and / . _ - in the path")
			continue
		}
		if otherFiles(b) {
			fmt.Fprintf(w.out, "  %s already holds other files: type a new folder\n", b)
			continue
		}
		return b
	}
}

func (w *wiz) signedIn(ctx context.Context) bool {
	r := w.newRemote()
	return r.CheckConf() == nil && r.Ping(ctx) == nil
}

// resticPassword creates secrets/restic.pw once and has it pasted back, so it is
// known to be saved somewhere else: without it the backups cannot be read.
func (w *wiz) resticPassword(base string) error {
	p := filepath.Join(base, "secrets", "restic.pw")
	if _, err := os.Lstat(p); err == nil {
		w.done("Backup password already set")
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if w.pick("Do you already have backups from an earlier install?", []string{
		"No, this is the first install: make a new password",
		"Yes: type their backup password",
	}, 0) == 1 {
		pw := ""
		for pw == "" { // twice: a typo would init a missing repo with it
			if pw = w.password(); pw == "" {
				continue
			}
			fmt.Fprintln(w.out, "  Again, to check it:")
			if w.password() != pw {
				fmt.Fprintln(w.out, "  The two do not match: type it again.")
				pw = ""
			}
		}
		if err := state.WriteFile(p, []byte(pw+"\n")); err != nil {
			return err
		}
		w.done("Backup password saved. If the last step says it is wrong, delete " + p + " and run setup again")
		return nil
	}
	pw := newPassword()
	fmt.Fprintf(w.out, `  This password locks your backups. Without it nobody, not even you, can open them.
  Save it now in your password manager:

      %s

`, pw)
	for w.line("Paste it here to confirm you saved it", "") != pw {
		fmt.Fprintln(w.out, "  That is not the same password: copy it again from above.")
	}
	if err := state.WriteFile(p, []byte(pw+"\n")); err != nil {
		return err
	}
	w.done("Backup password saved")
	return nil
}

func (w *wiz) keepFolders() bool {
	if len(w.c.Sets) == 0 || len(w.c.General.DriftRoots) == 0 {
		return false
	}
	fmt.Fprintln(w.out, "  Backed up now:")
	for _, s := range w.c.Sets {
		fmt.Fprintf(w.out, "    %s\n", strings.Join(s.Paths, ", "))
	}
	return w.pick("Keep these folders?", []string{"Yes, keep them", "No, choose again"}, 0) != 1
}

// chooseFolders makes one set per folder, the important ones in repo crit and
// first; their parent folders become monitored_folders and what lies next to them,
// once confirmed, unmonitored_paths.
func (w *wiz) chooseFolders(ctx context.Context, d Deps) error {
	var paths []string
	for {
		paths = w.askFolders(paths)
		if err := w.buildSets(ctx, paths, w.markImportant(paths), d); err != nil {
			return err
		}
		ignore, _ := sets.Drift(w.c) // an unreadable root alerts at each run instead
		if w.confirmIgnore(ignore) {
			w.c.General.DriftIgnore = ignore
			return nil
		}
	}
}

func (w *wiz) askFolders(paths []string) []string {
	fmt.Fprintln(w.out, "  Type the folders to back up, one per line (full path). Enter on an empty line when done.")
	for _, p := range paths {
		fmt.Fprintf(w.out, "    %s\n", p)
	}
	for {
		p := w.line("folder", "")
		if p == "" {
			if len(paths) > 0 {
				return paths
			}
			fmt.Fprintln(w.out, "  Type at least one folder")
			continue
		}
		if err := w.checkFolder(p, paths); err != nil {
			fmt.Fprintf(w.out, "  %v\n", err)
			continue
		}
		paths = append(paths, filepath.Clean(p))
	}
}

func (w *wiz) checkFolder(p string, have []string) error {
	if !filepath.IsAbs(p) {
		return errors.New("type the full path, starting with /")
	}
	p = filepath.Clean(p)
	fi, err := os.Stat(p)
	switch {
	case err != nil:
		return fmt.Errorf("%s does not exist", p)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a folder", p)
	}
	base := w.c.General.BaseDir
	for _, n := range append(slices.Clone(config.SystemNever), base) {
		if config.Within(p, n) || config.Within(n, p) {
			return fmt.Errorf("%s holds the system or this program and cannot be backed up", p)
		}
	}
	for _, h := range have {
		if config.Within(p, h) || config.Within(h, p) {
			return fmt.Errorf("%s overlaps %s, already in the list", p, h)
		}
	}
	return nil
}

func (w *wiz) markImportant(paths []string) []bool {
	on := make([]bool, len(paths))
	if len(paths) < 2 {
		return on
	}
	for cur := 0; ; {
		rows := make([]string, 0, len(paths)+1)
		for i, p := range paths {
			box := "[ ] "
			if on[i] {
				box = "[x] "
			}
			rows = append(rows, box+p)
		}
		title := "Mark the most important: they upload first, and keep backing up if the remote fills up"
		if cur = w.pick(title, append(rows, "Continue ›"), cur); cur < 0 || cur == len(paths) {
			return on
		}
		on[cur] = !on[cur]
	}
}

var notName = regexp.MustCompile(`[^a-z0-9]+`)

// buildSets replaces the sets, the repos they use and the monitored folders; a set
// holding the compose files of running apps gets hooks that stop and start them.
func (w *wiz) buildSets(ctx context.Context, paths []string, important []bool, d Deps) error {
	c := w.c
	apps, err := d.Apps(ctx)
	if err != nil {
		fmt.Fprintf(w.out, "  · Apps not checked: %s\n", firstLine(err))
	}
	var list []config.Set
	repos := map[string]config.Repo{}
	taken := map[string]bool{}
	diskOnly := slices.DeleteFunc(slices.Clone(c.Sets), func(s config.Set) bool { return s.Repo != "" }) // edited by hand, in [disk]
	for _, s := range diskOnly {
		taken[s.Name] = true
	}
	for _, first := range []bool{true, false} {
		for i, p := range paths {
			if important[i] != first {
				continue
			}
			repo := "main"
			if first {
				repo = "crit"
			}
			repos[repo] = cmp.Or(c.Repos[repo], config.Repo{Remote: "offsite/restic-" + repo})
			s := config.Set{Name: setName(p, taken), Repo: repo, Order: len(list) + 1, Paths: []string{p}, HookTimeout: config.DefaultHookTimeout}
			if err := d.Btrfs(ctx, s.Name, s.Paths); err != nil {
				fmt.Fprintf(w.out, "  · %s: copied while in use (no snapshot: %s)\n", p, firstLine(err))
			} else {
				s.Snapshot = "btrfs"
				w.done(p + ": copied from a snapshot, as it was at one instant")
			}
			if err := w.appHooks(&s, appsIn(apps, p)); err != nil {
				return err
			}
			list = append(list, s)
		}
	}
	var roots []string
	for _, p := range paths {
		if r := filepath.Dir(p); !slices.Contains(roots, r) {
			roots = append(roots, r)
		}
	}
	slices.Sort(roots)
	c.Sets, c.Repos = append(list, diskOnly...), repos
	c.General.DriftRoots, c.General.DriftIgnore = roots, nil
	return nil
}

var projectRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// appsIn names the apps with a compose file inside dir; user guide §14 wants each project's files and bind mounts in its folder.
func appsIn(apps []App, dir string) []string {
	var names []string
	for _, a := range apps {
		if projectRE.MatchString(a.Name) && slices.ContainsFunc(a.Files, func(f string) bool { return config.Within(f, dir) }) {
			names = append(names, a.Name)
		}
	}
	return names
}

// appHooks writes etc/hooks/<set>-pre.sh and -post.sh to stop and start apps
// around the snapshot, or around the whole backup when there is none, which
// is asked first: the initial backup can take days.
func (w *wiz) appHooks(s *config.Set, apps []string) error {
	if len(apps) == 0 {
		return nil
	}
	list := strings.Join(apps, ", ")
	if s.Snapshot == "" && w.pick("Apps "+list+" keep their data in "+s.Paths[0]+". Stop them while it is backed up?", []string{
		"Yes, stop them: a safe copy, but they are offline meanwhile (the initial backup takes days)",
		"No, keep them running: files being written may be copied half-done",
	}, 0) != 0 {
		return nil
	}
	// post starts only what pre found running: not one-shot services, nor ones stopped on purpose.
	// A list post could not start (or never ran for) stays, and the next pre keeps it.
	head := "#!/bin/sh\n# written by internxt-offsite setup\nst=$(dirname \"$0\")/../../state\n"
	pre, post := head+"set -e\n", head+"rc=0\n"
	for _, a := range apps {
		f := `"$st/hook-` + s.Name + "-" + a + `.running"`
		pre += "[ -s " + f + " ] || docker compose -p " + a + " ps --services --status running > " + f + "\ndocker compose -p " + a + " stop\n"
		post += "svc=$(cat " + f + " 2>/dev/null) || svc=\n" +
			"if [ -z \"$svc\" ] || docker compose -p " + a + " start $svc; then rm -f " + f + "; else rc=1; fi\n"
	}
	s.PreHook, s.PostHook = "etc/hooks/"+s.Name+"-pre.sh", "etc/hooks/"+s.Name+"-post.sh"
	for f, data := range map[string]string{s.PreHook: pre, s.PostHook: post + "exit $rc\n"} {
		if err := writeScript(filepath.Join(w.c.General.BaseDir, f), data); err != nil {
			return err
		}
	}
	if s.Snapshot != "" {
		w.done("Apps " + list + ": paused for a few seconds while the snapshot is taken")
	} else {
		w.done("Apps " + list + ": stopped while this folder is backed up")
	}
	return nil
}

// writeScript writes a hook 0700; hooks refuse to run one that others can write.
func writeScript(path, data string) error {
	if err := state.WriteFile(path, []byte(data)); err != nil {
		return err
	}
	return os.Chmod(path, 0o700) //nolint:gosec // a hook must be executable; root-only like hooks.Trusted wants
}

// setName is p's folder name as a set name, unique among taken.
func setName(p string, taken map[string]bool) string {
	n := cmp.Or(strings.Trim(notName.ReplaceAllString(strings.ToLower(filepath.Base(p)), "-"), "-"), "folder")
	if slices.Contains(config.ReservedTags, n) {
		n += "-folder"
	}
	name := n
	for i := 2; taken[name]; i++ {
		name = fmt.Sprintf("%s-%d", n, i)
	}
	taken[name] = true
	return name
}

func (w *wiz) confirmIgnore(ignore []string) bool {
	if len(ignore) == 0 {
		return true
	}
	fmt.Fprintln(w.out, "  Next to them, these will NOT be backed up:")
	for i, p := range ignore {
		if i == 12 {
			fmt.Fprintf(w.out, "    ... and %d more\n", len(ignore)-i)
			break
		}
		fmt.Fprintf(w.out, "    %s\n", p)
	}
	fmt.Fprintln(w.out, "  You will be told when a new folder appears there.")
	return w.pick("Is that right?", []string{"Yes", "No, add folders"}, 0) != 1
}

// alerts creates the Healthchecks checks from an API key, so each backup that
// fails or stops sends an email; skipping them needs a second answer. Alerts
// made by hand (no key) are recreated from a key, or kept as they are.
func (w *wiz) alerts(ctx context.Context, base string, create func(context.Context, string) ([]byte, error)) error {
	byHand := false
	if n := w.c.Notify; n.Type == "healthchecks" {
		if _, err := notify.New(n, base); err == nil {
			if _, err := os.Stat(filepath.Join(base, notify.KeyFile)); err == nil {
				w.done("Alerts already set")
				return nil
			}
			byHand = true
		}
	}
	prompt := "API key (Enter to skip)"
	if byHand {
		prompt = "API key (Enter keeps them as they are)"
		fmt.Fprintf(w.out, `  Your alerts were set up by hand. With an API key, setup recreates them:
    the checks with the slugs %s are updated in place (same ping URLs),
    and the daily alert reacts sooner on its own once the initial backup ends.
    In your project: Settings › API Access › Create API key (not the read-only one)
`, notify.CheckName("*"))
	} else {
		fmt.Fprint(w.out, `  Get an email when a backup fails or stops (free):
    1. Create an account at https://healthchecks.io
    2. In your project: Settings › API Access › Create API key (not the read-only one)
`)
	}
	for {
		key := w.line(prompt, "")
		if key == "" && byHand {
			w.done("Alerts kept as they are")
			return nil
		}
		if key == "" {
			if w.pick("Without alerts nobody tells you when backups stop. Skip them?", []string{"No, go back", "Yes, skip alerts"}, 0) == 1 {
				w.c.Notify = config.Notify{Type: "none"}
				return nil
			}
			continue
		}
		if err := w.createAlerts(ctx, base, key, create); !errors.Is(err, errRefused) {
			return err
		}
	}
}

var errRefused = errors.New("the alerts were not created")

// createAlerts creates or updates the checks and keeps the key; tick then
// lowers the daily grace again after the seed. errRefused: the error is shown.
func (w *wiz) createAlerts(ctx context.Context, base, key string, create func(context.Context, string) ([]byte, error)) error {
	fmt.Fprintln(w.out, "  creating the alerts...")
	urls, err := create(ctx, key)
	if err != nil {
		fmt.Fprintf(w.out, "  %v\n", err)
		return errRefused
	}
	if err := state.WriteFile(filepath.Join(base, notify.KeyFile), []byte(key+"\n")); err != nil {
		return err
	}
	if err := state.WriteFile(filepath.Join(base, "secrets", "hc.url"), urls); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(base, notify.GraceMark)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	w.c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	w.done("Alerts created: you get an email when a backup fails or stops")
	return nil
}
