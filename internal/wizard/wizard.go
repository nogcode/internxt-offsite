// Package wizard is the interactive config editor: arrow-key menus that show
// every value, and a line prompt for the one being edited.
package wizard

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/transport"
	"golang.org/x/term"
)

var (
	errEOF         = errors.New("input ended; config not written")
	errInterrupted = errors.New("interrupted; config not written")
)

// abort unwinds the prompt stack when input ends; Run recovers it.
type abort struct{ err error }

type wiz struct {
	in       *bufio.Reader
	tty      int // fd of in when it is a terminal, else -1
	out      io.Writer
	c        *config.Config
	launch   func(rclone, conf, stdin string, args ...string) error
	mkRemote func(*config.Config) *transport.Remote // the login's remote; nil: transport.NewRemote
	restic   atomic.Bool                            // Restore: a restic call is running
	leave    func()                                 // Restore: after a signal, puts the terminal back and exits 130
}

const (
	mainTitle = "internxt-offsite config"
	hint      = "↑↓ move · enter select · space toggle · esc back"
)

var mainMenu = []string{
	"General", "Repos", "Backup sets", "Schedule", "Bandwidth", "Alerts", "Recovery kit",
	"Internxt login", "Save and quit", "Quit without saving",
}

// Run edits the config at path (or a default one if it does not exist) by
// prompting on in and out, and writes it only when the user chooses to.
// launch runs rclone for the Internxt login; cmd passes Rclone.
func Run(in io.Reader, out io.Writer, path string, launch func(rclone, conf, stdin string, args ...string) error) (err error) {
	c, err := config.Load(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		c = config.Default()
		c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}, "main": {Remote: "offsite/restic-main"}}
	case c == nil:
		return &exitcode.Error{Code: exitcode.Usage, Err: err}
	case err != nil:
		fmt.Fprintf(out, "The current config has problems:\n%v\n", err)
	}
	w := newWiz(in, out)
	w.c, w.launch = c, launch
	before := make([]config.Set, len(c.Sets))
	for i, s := range c.Sets {
		s.Paths = slices.Clone(s.Paths)
		before[i] = s
	}
	defer catch(&err)
	for cur := 0; ; {
		switch cur = w.pick(mainTitle, mainMenu, cur); cur {
		case -1:
			cur = len(mainMenu) - 1 // esc and q only point at quit: edits are dropped on purpose
		case 0:
			w.form(w.general)
		case 1:
			w.form(w.repos)
		case 2:
			w.form(w.sets)
		case 3:
			w.form(w.schedule)
		case 4:
			w.form(w.bandwidth)
		case 5:
			w.form(w.notify)
		case 6:
			w.form(w.escrow)
		case 7:
			w.login()
		case 8:
			if err := c.Validate(); err != nil {
				fmt.Fprintf(out, "Not saved, fix this first:\n%v\n", err)
				continue
			}
			if err := config.Write(path, c); err != nil {
				return err
			}
			fmt.Fprintln(out, "Config written to", path)
			for _, name := range strange(before, c.Sets) {
				fmt.Fprintf(out, "Note: the snapshots that set %q already has stay in the remote, but they no longer match the config: "+
					"the deletion check will stop forget and prune until you review it (status says how).\n", name)
			}
			return nil
		case 9:
			return nil
		}
	}
}

// strange names the sets of before whose snapshots the deletion check will not
// recognise under after: renamed, removed, moved to another repo or with a path less.
func strange(before, after []config.Set) []string {
	var names []string
	for _, o := range before {
		if o.Repo == "" { // a disk-only set has no snapshots in the remote
			continue
		}
		i := slices.IndexFunc(after, func(s config.Set) bool { return s.Name == o.Name && s.Repo == o.Repo })
		if i < 0 || slices.ContainsFunc(o.Paths, func(p string) bool { return !slices.Contains(after[i].Paths, p) }) {
			names = append(names, o.Name)
		}
	}
	return names
}

func (w *wiz) general() (string, []item) {
	c := w.c
	return "General", []item{
		w.text("general.base_dir", "Install folder (base_dir, full path)", &c.General.BaseDir),
		w.many("general.monitored_folders", "Monitored folders", "monitored folder", &c.General.DriftRoots),
		w.many("general.unmonitored_paths", "Unmonitored paths", "unmonitored path", &c.General.DriftIgnore),
		w.duration("initial_backup.batch_upload_time", "Initial backup: time per batch", &c.Seed.TrancheTarget),
		w.retention("retention.default", "Default retention", &c.Retention.Default),
	}
}

const cronHint = " (cron: minute hour day month weekday)"

func (w *wiz) schedule() (string, []item) {
	s := &w.c.Schedule
	return "Schedule", []item{
		w.text("schedule.backup", "Backup schedule"+cronHint, &s.Run),
		w.text("schedule.verify", "Verification schedule"+cronHint, &s.Verify),
		w.text("schedule.maintenance", "Maintenance schedule"+cronHint, &s.Maintenance),
		number(w, "schedule.max_retries", "Retries of a task that was cut or lost the network", &s.MaxRetries),
	}
}

func (w *wiz) bandwidth() (string, []item) {
	b := &w.c.Bandwidth
	return "Bandwidth", []item{
		w.text("bandwidth.speed_limits", "Speed limits (e.g. 08:00,5M 23:00,25M)", &b.Timetable),
		number(w, "bandwidth.connections", "Connections (1-8)", &b.Connections),
	}
}

func (w *wiz) escrow() (string, []item) {
	return "Recovery kit", []item{w.many("recovery_kit.public_keys", "Public keys", "public key (age1... or age1yubikey1...)", &w.c.Escrow.Recipients)}
}

func (w *wiz) notify() (string, []item) {
	n := &w.c.Notify
	items := []item{{label: "Alert service", value: n.Type, key: "alerts.type", do: func() bool {
		types := []string{"healthchecks", "none"}
		if i := w.pick("Alert service", types, max(slices.Index(types, n.Type), 0)); i >= 0 {
			n.Type = types[i]
		}
		switch {
		case n.Type == "none":
			n.URLFile = ""
		case n.URLFile == "":
			n.URLFile = "secrets/hc.url"
		}
		return false
	}}}
	if n.Type == "healthchecks" {
		items = append(items, w.text("alerts.ping_urls_file",
			`Ping URLs file (under secrets/, one "<check> <ping-url>" line per check: daily, seed, tripwire, verify, monthly)`, &n.URLFile))
	}
	return "Alerts", items
}

// login answers rclone's own login dialogue on its stdin, so the operator sees
// only the wizard's questions, then checks the result: exit 0 is no proof
// (with 2FA and no --all rclone exits 0 without a token). It reports whether the login works.
func (w *wiz) login() bool {
	if err := w.problems("general.base_dir"); err != nil {
		fmt.Fprintf(w.out, "  %v\n", err)
		return false
	}
	r := w.newRemote()
	for _, p := range []string{r.Rclone, filepath.Dir(r.Conf)} {
		if _, err := os.Stat(p); err != nil {
			fmt.Fprintf(w.out, "  %s is missing: run install first\n", p)
			return false
		}
	}
	// reconnect keeps a working [inxt]; create would wipe it on the first answer
	args := []string{"config", "reconnect", "inxt:"}
	var answers []string
	err := r.CheckConf()
	fresh := errors.Is(err, fs.ErrNotExist)
	switch {
	case fresh:
		// --all asks email and password; --no-output keeps the token off stdout
		args = []string{"config", "create", "inxt", "internxt", "--all", "--no-output"}
	case err != nil:
		fmt.Fprintf(w.out, "  %s; login not started (for a new login, move the file away and choose Internxt login again)\n", firstLine(err))
		return false
	}
	var pass string
	if fresh {
		email := w.line("email", "")
		if email != "" {
			pass = w.password()
		}
		if email == "" || pass == "" {
			fmt.Fprintln(w.out, "  login cancelled")
			return false
		}
		if strings.TrimSpace(pass) != pass {
			fmt.Fprintln(w.out, "  login not started: rclone drops spaces at the ends of a password it reads from its input")
			return false
		}
		if !utf8.ValidString(pass) {
			// rclone asks again for such a password, which shifts every later answer
			fmt.Fprintln(w.out, "  login not started: the password is not valid UTF-8")
			return false
		}
		// --all order: email; "y" = type my own password; password; confirmation; "n" = no advanced config
		answers = []string{email, "y", pass, pass, "n"}
	}
	// read by rclone only when Internxt says the account has 2FA
	code := w.line("2FA code (blank if the account has none)", "")
	fmt.Fprintln(w.out, "  logging in...")
	if err := w.launch(r.Rclone, r.Conf, strings.Join(append(answers, code), "\n")+"\n", args...); err != nil {
		why := loginError(err.Error(), pass, code)
		if fresh {
			// rclone saves each answer at once: a half-made [inxt] would turn every retry into a reconnect
			_ = os.Remove(r.Conf)
			fmt.Fprintf(w.out, "  login failed: %s\n", why)
		} else if why == need2FA {
			fmt.Fprintf(w.out, "  login failed: %s\n", why)
		} else {
			fmt.Fprintf(w.out, "  login failed: %s; if the email or password changed, remove %s and choose Internxt login again\n", why, r.Conf)
		}
		return false
	}
	err = r.CheckConf()
	if err == nil {
		err = r.Ping(context.Background())
	}
	if err != nil {
		fmt.Fprintf(w.out, "  %s\n", firstLine(err))
		return false
	}
	fmt.Fprintln(w.out, "  login OK")
	return true
}

func (w *wiz) newRemote() *transport.Remote {
	if w.mkRemote != nil {
		return w.mkRemote(w.c)
	}
	return transport.NewRemote(w.c)
}

// password reads one line without echo when the input is a terminal. The
// Reader holds no read-ahead there: a cooked terminal read returns one line at
// most, and pick's raw reads return only the keys pressed in the menu.
func (w *wiz) password() string {
	if w.tty < 0 {
		fmt.Fprint(w.out, "password> ")
		return w.readLine() // untrimmed, so login can refuse spaces at the ends
	}
	fmt.Fprint(w.out, "password> ")
	// Ctrl-C would kill the wizard before ReadPassword turns echo back on
	if st, err := term.GetState(w.tty); err == nil {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		defer func() { signal.Stop(sig); close(sig) }()
		go func() {
			if _, ok := <-sig; ok {
				_ = term.Restore(w.tty, st)
				fmt.Fprintln(w.out)
				os.Exit(130)
			}
		}()
	}
	b, err := term.ReadPassword(w.tty)
	fmt.Fprintln(w.out)
	if err != nil {
		panic(abort{fmt.Errorf("read input: %w", err)})
	}
	return string(b)
}

var authRE = regexp.MustCompile(transport.AuthPattern)

const need2FA = "the account has 2FA: choose Internxt login again and type the code"

// loginError words rclone's last log message on one line; it never repeats what was typed.
func loginError(msg, pass, code string) string {
	if pass != "" && strings.Contains(msg, pass) || code != "" && strings.Contains(msg, code) {
		return "rclone's message is not shown because it contains what you typed"
	}
	// a body that is not JSON (a proxy's HTML page) comes whole, in several lines, before "(status N)"
	msg = strings.TrimPrefix(strings.Join(strings.Fields(msg), " "), "login failed: ")
	if len(msg) > 240 {
		msg = msg[:180] + " ... " + msg[len(msg)-40:]
	}
	switch {
	case strings.Contains(msg, "Failed to read line"): // rclone asked more than was answered
		if code == "" {
			return need2FA
		}
		return "rclone asked an unexpected question (" + msg + ")"
	case transport.TransportRE.MatchString(msg):
		return "cannot reach Internxt (" + msg + ")"
	case authRE.MatchString(msg):
		return "Internxt refused the email, password or 2FA code (" + msg + ")"
	}
	return msg
}

func firstLine(err error) string {
	l, _, _ := strings.Cut(err.Error(), "\n")
	return l
}

// rcloneTimeout bounds a login: a stuck network must not hang the wizard.
var rcloneTimeout = 2 * time.Minute

// Rclone runs rclone with stdin as its answers: with stdout not a terminal rclone
// reads plain lines, and stdin closing turns an unexpected question into a failure.
// Its output is discarded; the error carries its last log message.
func Rclone(rclone, conf, stdin string, args ...string) error {
	// Ctrl-C ends rclone, not the wizard with its unsaved edits and a half-made conf
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, rcloneTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, rclone, args...) //nolint:gosec // the installed rclone, args fixed by login
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	// rclone creates a new conf 0600 itself
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "RCLONE_CONFIG=" + conf}
	err := cmd.Run()
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return errors.New("interrupted")
	case ctx.Err() != nil:
		return fmt.Errorf("rclone did not finish within %v", rcloneTimeout)
	case err == nil:
		return nil
	}
	out := stderr.String()
	// "<date> <time> NOTICE: Fatal error: <err>" or "<date> <time> CRITICAL: <err>"; <err> can span lines
	for _, m := range []string{"Fatal error: ", "CRITICAL: ", "ERROR : "} {
		if i := strings.LastIndex(out, m); i >= 0 {
			return errors.New(out[i+len(m):])
		}
	}
	return fmt.Errorf("rclone: %w", err)
}

func (w *wiz) keep(key string, k *config.Keep) {
	num(w, key+".daily", "keep daily", &k.Daily)
	num(w, key+".weekly", "keep weekly", &k.Weekly)
	num(w, key+".monthly", "keep monthly", &k.Monthly)
	num(w, key, "keep yearly", &k.Yearly) // group key: the all-zero error is fixed here
}

func (w *wiz) repos() (string, []item) {
	var items []item
	for _, name := range slices.Sorted(maps.Keys(w.c.Repos)) {
		items = append(items, item{label: name, value: w.c.Repos[name].Remote, key: "repos." + name, do: func() bool {
			w.form(func() (string, []item) { return w.repo(name) })
			return false
		}})
	}
	return "Repos", append(items, item{label: "+ Add repo", do: func() bool { w.addRepo(); return false }})
}

func (w *wiz) repo(name string) (string, []item) {
	return "Repos › " + name, []item{
		{label: "Remote folder", value: w.c.Repos[name].Remote, key: "repos." + name + ".remote", do: func() bool { w.remote(name); return false }},
		{label: "Remove repo", do: func() bool {
			ok := w.confirm("Remove repo '" + name + "'?")
			if ok {
				delete(w.c.Repos, name)
			}
			return ok
		}},
	}
}

func (w *wiz) remote(name string) {
	w.field("repos."+name+".remote", "Remote folder", w.c.Repos[name].Remote, func(s string) error {
		w.c.Repos[name] = config.Repo{Remote: s}
		return nil
	})
}

// addRepo asks a new repo's name (blank cancels) and its remote folder.
func (w *wiz) addRepo() {
	var name string
	w.field("", "New repo name (a-z, 0-9 and -)", "", func(s string) error {
		if _, dup := w.c.Repos[s]; dup {
			return fmt.Errorf("repo %q exists", s)
		}
		if s != "" && !config.NameRE.MatchString(s) {
			return errors.New("use only a-z, 0-9 and -")
		}
		name = s
		return nil
	})
	if name == "" {
		return
	}
	if w.c.Repos == nil {
		w.c.Repos = map[string]config.Repo{}
	}
	w.c.Repos[name] = config.Repo{Remote: "offsite/restic-" + name}
	w.remote(name)
}

func (w *wiz) sets() (string, []item) {
	var items []item
	for i, s := range w.c.Sets {
		items = append(items, item{
			label: s.Name, value: "repo " + cmp.Or(s.Repo, "-") + " · " + cmp.Or(strings.Join(s.Paths, ", "), "-"),
			key: fmt.Sprintf("set[%d]", i), do: func() bool {
				w.form(func() (string, []item) { return w.set(i) })
				return false
			},
		})
	}
	return "Backup sets", append(items, item{label: "+ Add backup set", do: func() bool { w.addSet(); return false }})
}

// addSet asks a new set's name (blank cancels) and repo, then opens it.
func (w *wiz) addSet() {
	repos := slices.Sorted(maps.Keys(w.c.Repos))
	if len(repos) == 0 {
		fmt.Fprintln(w.out, "  add a repo first")
		return
	}
	i := len(w.c.Sets)
	w.c.Sets = append(w.c.Sets, config.Set{Repo: repos[0], Order: i + 1, HookTimeout: config.DefaultHookTimeout})
	if w.setName(i); w.c.Sets[i].Name == "" {
		w.c.Sets = w.c.Sets[:i]
		return
	}
	if len(repos) > 1 {
		w.setRepo(&w.c.Sets[i])
	}
	w.form(func() (string, []item) { return w.set(i) })
}

func (w *wiz) set(i int) (string, []item) {
	k := fmt.Sprintf("set[%d]", i)
	s := &w.c.Sets[i]
	items := []item{
		{label: "Name", value: s.Name, key: k + ".name", do: func() bool { w.setName(i); return false }},
		{label: "Repo", value: s.Repo, key: k + ".repo", do: func() bool { w.setRepo(s); return false }},
		number(w, k+".order", "Backup order (lowest first)", &s.Order),
		w.many(k+".paths", "Paths", "path", &s.Paths),
		w.text(k+".exclude_file", "Exclude file (relative to base_dir)", &s.ExcludeFile),
		toggle(k+".snapshot", "Btrfs snapshot", s.Snapshot == "btrfs", func(on bool) {
			s.Snapshot = ""
			if on {
				s.Snapshot = "btrfs"
			}
		}),
		w.text(k+".pre_hook", "Pre hook (relative to base_dir)", &s.PreHook),
		w.text(k+".post_hook", "Post hook (relative to base_dir)", &s.PostHook),
		w.duration(k+".hook_timeout", "Hook timeout", &s.HookTimeout),
		number(w, k+".expected_size.min_files", "Minimum files (0 = off)", &s.Sanity.MinFiles),
		number(w, k+".expected_size.min_bytes", "Minimum bytes (0 = off)", &s.Sanity.MinBytes),
		number(w, k+".expected_size.max_shrink_pct", "Shrink limit % (0 = off)", &s.Sanity.MaxShrinkPct),
		toggle("", "Custom retention (replaces the default)", s.Retention != nil, func(on bool) {
			s.Retention = nil
			if on {
				r := w.c.Retention.Default
				s.Retention = &r
			}
		}),
	}
	if s.Retention != nil {
		items = append(items, w.retention(k+".retention", "Retention", s.Retention))
	}
	return "Backup sets › " + s.Name, append(items, item{label: "Remove backup set", do: func() bool {
		ok := w.confirm("Remove backup set '" + s.Name + "'?")
		if ok {
			w.c.Sets = slices.Delete(w.c.Sets, i, i+1)
		}
		return ok
	}})
}

func (w *wiz) setName(i int) {
	s := &w.c.Sets[i]
	w.field(fmt.Sprintf("set[%d].name", i), "Set name (a-z, 0-9 and -)", s.Name, func(v string) error {
		for j, o := range w.c.Sets {
			if j != i && o.Name == v {
				return fmt.Errorf("set %q exists", v)
			}
		}
		s.Name = v
		return nil
	})
}

func (w *wiz) setRepo(s *config.Set) {
	repos := slices.Sorted(maps.Keys(w.c.Repos))
	if len(repos) == 0 {
		fmt.Fprintln(w.out, "  add a repo first")
		return
	}
	if j := w.pick("Repo", repos, max(slices.Index(repos, s.Repo), 0)); j >= 0 {
		s.Repo = repos[j]
	}
}

func newWiz(in io.Reader, out io.Writer) *wiz {
	w := &wiz{in: bufio.NewReader(in), tty: -1, out: out}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // fd fits int
		w.tty = int(f.Fd()) //nolint:gosec // fd fits int
	}
	return w
}

// item is one form row; do edits it and returns true to close the form.
type item struct {
	label, value string
	key          string // Validate's key whose first problem the row shows
	do           func() bool
}

// form shows menu's items as "label  value" rows plus "‹ back", and runs the
// chosen one, until back is chosen or an item's do returns true.
func (w *wiz) form(menu func() (string, []item)) {
	for cur := 0; ; {
		title, items := menu()
		pad := 0
		for _, it := range items {
			pad = max(pad, utf8.RuneCountInString(it.label))
		}
		rows := make([]string, 0, len(items)+1)
		for _, it := range items {
			r := it.label
			if it.value != "" {
				r += strings.Repeat(" ", pad-utf8.RuneCountInString(it.label)+2) + it.value
			}
			if p := w.problem(it.key); p != "" {
				r += "  ! " + p
			}
			rows = append(rows, r)
		}
		cur = w.pick(title, append(rows, "‹ back"), min(cur, len(items)))
		if cur < 0 || cur == len(items) || items[cur].do() {
			return
		}
	}
}

// row is a prompt label's part before " (": "Backup order (lowest first)" shows as "order".
func row(label string) string {
	r, _, _ := strings.Cut(label, " (")
	return r
}

func (w *wiz) text(key, label string, p *string) item {
	return item{row(label), cmp.Or(*p, "-"), key, func() bool { w.str(key, label, p); return false }}
}

func number[T int | int64](w *wiz, key, label string, p *T) item {
	return item{row(label), strconv.FormatInt(int64(*p), 10), key, func() bool { num(w, key, label, p); return false }}
}

func (w *wiz) duration(key, label string, p *config.Duration) item {
	v, _ := p.MarshalText()
	return item{row(label), string(v), key, func() bool { w.dur(key, label, p); return false }}
}

func (w *wiz) retention(key, label string, k *config.Keep) item {
	v := fmt.Sprintf("%d daily, %d weekly, %d monthly, %d yearly", k.Daily, k.Weekly, k.Monthly, k.Yearly)
	return item{label, v, key, func() bool { w.keep(key, k); return false }}
}

func (w *wiz) many(key, label, entry string, p *[]string) item {
	return item{label, cmp.Or(strings.Join(*p, ", "), "-"), key, func() bool { w.list(label, entry, key, p); return false }}
}

func toggle(key, label string, on bool, set func(bool)) item {
	box := "[ ] "
	if on {
		box = "[x] "
	}
	return item{label: box + row(label), key: key, do: func() bool { set(!on); return false }}
}

func (w *wiz) confirm(q string) bool { return w.pick(q, []string{"no", "yes"}, 0) == 1 }

// list shows *p one value per row: choosing one edits it, "+ add" appends one.
func (w *wiz) list(title, entry, key string, p *[]string) {
	w.form(func() (string, []item) {
		var items []item
		for i, v := range *p {
			items = append(items, item{label: v, key: fmt.Sprintf("%s[%d]", key, i), do: func() bool { w.entry(entry, key, p, i); return false }})
		}
		return title, append(items, item{label: "+ add", do: func() bool { w.entry(entry, key, p, len(*p)); return false }})
	})
}

// entry prompts for (*p)[i], or a new value when i == len(*p): blank keeps it
// (or adds nothing), "-" removes it, and a value Validate refuses is asked again.
func (w *wiz) entry(label, key string, p *[]string, i int) {
	old := *p
	if i < len(old) {
		label += " (Enter keeps it, - removes it)"
	}
	for {
		cur := ""
		if i < len(old) {
			cur = old[i]
		}
		s := w.line(label, cur)
		if s == cur {
			*p = old
			return
		}
		v := slices.Clone(old)
		switch {
		case s == "-":
			if i < len(old) {
				v = slices.Delete(v, i, i+1)
			}
			if *p = v; len(v) == 0 {
				*p = nil
			}
			return
		case i < len(old):
			v[i] = s
		default:
			v = append(v, s)
		}
		*p = v
		err := w.problems(fmt.Sprintf("%s[%d]", key, i))
		if err == nil {
			return
		}
		fmt.Fprintf(w.out, "  %v\n", err)
	}
}

const (
	keyNone = iota
	keyUp
	keyDown
	keyEnter
	keyBack
)

// pick shows title and rows with a cursor on cur, and returns the row chosen
// with enter or space, or -1 for esc, q or ←. On a terminal it redraws itself
// on each key, scrolls rows that do not fit its height and erases itself at
// the end; elsewhere it prints once.
func (w *wiz) pick(title string, rows []string, cur int) int {
	eol, width, n := "\n", 0, len(rows) // n: rows shown
	if w.tty >= 0 {
		st, err := term.MakeRaw(w.tty)
		if err != nil {
			panic(abort{fmt.Errorf("terminal: %w", err)})
		}
		eol, width = "\r\n", 80
		if c, h, err := term.GetSize(w.tty); err == nil && c > 1 {
			width = c - 1
			n = min(n, max(h-3, 1)) // the title, the hint and the line the cursor ends on
		}
		fmt.Fprint(w.out, "\x1b[?25l") // hide the cursor
		defer func() { fmt.Fprint(w.out, "\x1b[?25h"); _ = term.Restore(w.tty, st) }()
	}
	top := 0
	draw := func() {
		top = max(min(top, cur), cur-n+1) // the cursor stays among the rows shown
		var b strings.Builder
		b.WriteString(clip(title, width) + eol)
		for i, r := range rows[top : top+n] {
			m := "  "
			if top+i == cur {
				m = "› "
			}
			b.WriteString(clip(m+r, width) + eol)
		}
		h := hint
		if n < len(rows) {
			h = fmt.Sprintf("%d/%d · %s", cur+1, len(rows), hint)
		}
		b.WriteString(clip(h, width) + eol)
		fmt.Fprint(w.out, b.String())
	}
	erase := func() {
		if w.tty >= 0 {
			fmt.Fprintf(w.out, "\x1b[%dA\x1b[J", n+2)
		}
	}
	draw()
	defer erase()
	for {
		switch w.key() {
		case keyUp:
			cur = (cur + len(rows) - 1) % len(rows)
		case keyDown:
			cur = (cur + 1) % len(rows)
		case keyEnter:
			return cur
		case keyBack:
			return -1
		default:
			continue
		}
		if w.tty >= 0 {
			erase()
			draw()
		}
	}
}

// clip cuts s to n runes (none when n is 0) so a row never wraps.
// shortcut: counts runes, not display cells; wide characters can still wrap.
func clip(s string, n int) string {
	if r := []rune(s); n > 0 && len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// key reads one key: ↑/k, ↓/j/Tab, enter/space/→, and esc/q/← for back.
func (w *wiz) key() int {
	switch w.byte() {
	case 3: // Ctrl-C: raw mode delivers it as a byte, not a signal
		panic(abort{errInterrupted})
	case 4: // Ctrl-D
		panic(abort{errEOF})
	case '\r', '\n', ' ':
		return keyEnter
	case 'k':
		return keyUp
	case 'j', '\t':
		return keyDown
	case 'q':
		return keyBack
	case 0x1b:
		// shortcut: an arrow's ESC [ X is taken to arrive in one read; a split one reads as esc
		if w.in.Buffered() == 0 {
			return keyBack
		}
		if b, _ := w.in.Peek(1); b[0] != '[' && b[0] != 'O' {
			return keyBack
		}
		w.byte()
		switch w.byte() {
		case 'A':
			return keyUp
		case 'B':
			return keyDown
		case 'C':
			return keyEnter
		case 'D':
			return keyBack
		}
	}
	return keyNone
}

func (w *wiz) byte() byte {
	b, err := w.in.ReadByte()
	if err != nil {
		panic(abort{readError(err)})
	}
	return b
}

func readError(err error) error {
	if errors.Is(err, io.EOF) {
		return errEOF
	}
	return fmt.Errorf("read input: %w", err)
}

// readLine returns the next input line without its line end.
func (w *wiz) readLine() string {
	s, err := w.in.ReadString('\n')
	if err != nil && (s == "" || !errors.Is(err, io.EOF)) {
		panic(abort{readError(err)})
	}
	return strings.TrimSuffix(strings.TrimSuffix(s, "\n"), "\r")
}

// line prints the prompt and returns the next trimmed input line; blank means cur.
func (w *wiz) line(label, cur string) string {
	if cur != "" {
		fmt.Fprintf(w.out, "%s [%s]> ", label, cur)
	} else {
		fmt.Fprintf(w.out, "%s> ", label)
	}
	return cmp.Or(strings.TrimSpace(w.readLine()), cur)
}

// field prompts until parse accepts the input and Validate reports nothing
// under key (skipped when key is empty). A blank line keeps cur and leaves,
// even when cur is invalid: the form row shows its problem.
func (w *wiz) field(key, label, cur string, parse func(string) error) {
	for {
		s := w.line(label, cur)
		if s == cur {
			_ = parse(cur) // undoes a refused value
			return
		}
		err := parse(s)
		if err == nil && key != "" {
			err = w.problems(key)
		}
		if err == nil {
			return
		}
		fmt.Fprintf(w.out, "  %v\n", err)
	}
}

// problems returns the validation errors for key and the keys below it.
func (w *wiz) problems(key string) error {
	j, ok := w.c.Validate().(interface{ Unwrap() []error })
	if !ok {
		return nil
	}
	var errs []error
	for _, e := range j.Unwrap() {
		if rest, ok := strings.CutPrefix(e.Error(), key); ok && rest != "" && strings.ContainsRune(":.[", rune(rest[0])) {
			errs = append(errs, e)
		}
	}
	return errors.Join(errs...)
}

// problem is the first of key's problems, without key: "weekly: must be >= 0".
func (w *wiz) problem(key string) string {
	err := w.problems(key)
	if err == nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(firstLine(err), key), "."), ": ")
}

func (w *wiz) str(key, label string, p *string) {
	w.field(key, label, *p, func(s string) error {
		if s == "-" {
			s = ""
		}
		*p = s
		return nil
	})
}

func num[T int | int64](w *wiz, key, label string, p *T) {
	w.field(key, label, strconv.FormatInt(int64(*p), 10), func(s string) error {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("%q is not a whole number", s)
		}
		*p = T(n)
		return nil
	})
}

func (w *wiz) dur(key, label string, p *config.Duration) {
	cur, _ := p.MarshalText()
	w.field(key, label+" (e.g. 30m, 20h)", string(cur), func(s string) error { return p.UnmarshalText([]byte(s)) })
}
