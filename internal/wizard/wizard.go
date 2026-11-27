// Package wizard is the interactive, rclone-config-style config editor.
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
	"time"
	"unicode/utf8"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/transport"
	"golang.org/x/term"
)

var errEOF = errors.New("input ended; config not written")

// abort unwinds the prompt stack when input ends; Run recovers it.
type abort struct{ err error }

type wiz struct {
	in     *bufio.Scanner
	tty    int // fd of in when it is a terminal, else -1
	out    io.Writer
	c      *config.Config
	launch func(rclone, conf, stdin string, args ...string) error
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
	w := &wiz{in: bufio.NewScanner(in), tty: -1, out: out, c: c, launch: launch}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // fd fits int
		w.tty = int(f.Fd()) //nolint:gosec // fd fits int
	}
	defer func() {
		if r := recover(); r != nil {
			a, ok := r.(abort)
			if !ok {
				panic(r)
			}
			err = a.err
		}
	}()
	fmt.Fprintln(out, `Blank input keeps the value in [brackets]; "-" clears an optional value.`)
	for {
		w.summary()
		switch w.menu("e) Edit general, seed and default retention", "r) Repos", "s) Sets",
			"c) Schedule", "b) Bandwidth", "n) Notifier", "y) Escrow recipients", "l) Internxt login",
			"w) Write and quit", "q) Quit without saving") {
		case "e":
			w.general()
		case "r":
			w.repos()
		case "s":
			w.sets()
		case "c":
			w.str("schedule.run", "backup cron", &c.Schedule.Run)
			w.str("schedule.verify", "verify cron", &c.Schedule.Verify)
			w.str("schedule.maintenance", "maintenance cron", &c.Schedule.Maintenance)
		case "b":
			w.str("bandwidth.timetable", "bwlimit timetable (e.g. 08:00,5M 23:00,25M)", &c.Bandwidth.Timetable)
			num(w, "bandwidth.connections", "connections", &c.Bandwidth.Connections)
		case "n":
			w.notify()
		case "y":
			w.list("recipient", &c.Escrow.Recipients, func(i int) error {
				return w.problems(fmt.Sprintf("escrow.recipients[%d]", i))
			})
		case "l":
			w.login()
		case "w":
			if err := c.Validate(); err != nil {
				fmt.Fprintf(out, "Not written:\n%v\n", err)
				continue
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return fmt.Errorf("create config dir: %w", err)
			}
			if err := config.Write(path, c); err != nil {
				return err
			}
			fmt.Fprintln(out, "Config written to", path)
			return nil
		case "q":
			return nil
		}
	}
}

func (w *wiz) summary() {
	c := w.c
	fmt.Fprintf(w.out, "\nbase_dir: %s\n", c.General.BaseDir)
	for _, n := range slices.Sorted(maps.Keys(c.Repos)) {
		fmt.Fprintf(w.out, "repo %s -> %s\n", n, c.Repos[n].Remote)
	}
	for _, s := range c.Sets {
		fmt.Fprintf(w.out, "set %s (repo %s): %s\n", s.Name, s.Repo, strings.Join(s.Paths, " "))
	}
	fmt.Fprintf(w.out, "notify: %s\n\n", c.Notify.Type)
}

func (w *wiz) general() {
	c := w.c
	w.str("general.base_dir", "base_dir (absolute)", &c.General.BaseDir)
	w.list("drift root", &c.General.DriftRoots, func(i int) error {
		return w.problems(fmt.Sprintf("general.drift_roots[%d]", i))
	})
	w.list("drift ignore path", &c.General.DriftIgnore, func(i int) error {
		return w.problems(fmt.Sprintf("general.drift_ignore[%d]", i))
	})
	w.dur("seed.tranche_target", "seed tranche target", &c.Seed.TrancheTarget)
	w.keep("retention.default", &c.Retention.Default)
}

// login answers rclone's own login dialogue on its stdin, so the operator sees
// only the wizard's questions, then checks the result: exit 0 is no proof
// (with 2FA and no --all rclone exits 0 without a token).
func (w *wiz) login() {
	if err := w.problems("general.base_dir"); err != nil {
		fmt.Fprintf(w.out, "  %v\n", err)
		return
	}
	r := transport.NewRemote(w.c)
	for _, p := range []string{r.Rclone, filepath.Dir(r.Conf)} {
		if _, err := os.Stat(p); err != nil {
			fmt.Fprintf(w.out, "  %s is missing: run install first\n", p)
			return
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
		fmt.Fprintf(w.out, "  %s; login not started (for a new login, move the file away and choose l again)\n", firstLine(err))
		return
	}
	var pass string
	if fresh {
		email := w.line("email", "")
		if email != "" {
			pass = w.password()
		}
		if email == "" || pass == "" {
			fmt.Fprintln(w.out, "  login cancelled")
			return
		}
		if strings.TrimSpace(pass) != pass {
			fmt.Fprintln(w.out, "  login not started: rclone drops spaces at the ends of a password it reads from its input")
			return
		}
		if !utf8.ValidString(pass) {
			// rclone asks again for such a password, which shifts every later answer
			fmt.Fprintln(w.out, "  login not started: the password is not valid UTF-8")
			return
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
			fmt.Fprintf(w.out, "  login failed: %s; if the email or password changed, remove %s and choose l again\n", why, r.Conf)
		}
		return
	}
	err = r.CheckConf()
	if err == nil {
		err = r.Ping(context.Background())
	}
	if err != nil {
		fmt.Fprintf(w.out, "  %s\n", firstLine(err))
		return
	}
	fmt.Fprintln(w.out, "  login OK")
}

// password reads one line without echo when the input is a terminal. The
// Scanner holds no read-ahead there: a terminal read returns one line at most.
func (w *wiz) password() string {
	if w.tty < 0 {
		w.line("password", "")
		return w.in.Text() // untrimmed, so login can refuse spaces at the ends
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

const need2FA = "the account has 2FA: choose l again and type the code"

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

func (w *wiz) repos() {
	names := func() []string { return slices.Sorted(maps.Keys(w.c.Repos)) }
	w.crud("repo", names, func() {
		var name string
		w.field("", "repo name ([a-z0-9-])", "", func(s string) error {
			if !config.NameRE.MatchString(s) {
				return errors.New("name must match [a-z0-9-]+")
			}
			if _, dup := w.c.Repos[s]; dup {
				return fmt.Errorf("repo %q exists", s)
			}
			name = s
			return nil
		})
		if w.c.Repos == nil {
			w.c.Repos = map[string]config.Repo{}
		}
		w.c.Repos[name] = config.Repo{Remote: "offsite/restic-" + name}
		w.repo(name)
	}, func(i int) { w.repo(names()[i]) }, func(i int) { delete(w.c.Repos, names()[i]) })
}

func (w *wiz) repo(name string) {
	w.field("repos."+name+".remote", "remote folder on the drive", w.c.Repos[name].Remote, func(s string) error {
		w.c.Repos[name] = config.Repo{Remote: s}
		return nil
	})
}

func (w *wiz) sets() {
	names := func() []string {
		var n []string
		for _, s := range w.c.Sets {
			n = append(n, s.Name)
		}
		return n
	}
	w.crud("set", names, func() {
		if len(w.c.Repos) == 0 {
			fmt.Fprintln(w.out, "  add a repo first")
			return
		}
		w.c.Sets = append(w.c.Sets, config.Set{Order: len(w.c.Sets) + 1, HookTimeout: config.DefaultHookTimeout})
		w.set(len(w.c.Sets) - 1)
	}, w.set, func(i int) { w.c.Sets = slices.Delete(w.c.Sets, i, i+1) })
}

func (w *wiz) set(i int) {
	k := fmt.Sprintf("set[%d]", i)
	s := &w.c.Sets[i]
	w.field(k+".name", "set name ([a-z0-9-])", s.Name, func(v string) error {
		for j, o := range w.c.Sets {
			if j != i && o.Name == v {
				return fmt.Errorf("set %q exists", v)
			}
		}
		s.Name = v
		return nil
	})
	if repos := slices.Sorted(maps.Keys(w.c.Repos)); len(repos) > 0 {
		cur := s.Repo
		if cur == "" && len(repos) == 1 {
			cur = repos[0]
		}
		s.Repo = repos[w.choose("repo", repos, cur)]
	}
	num(w, k+".order", "order (lower seeds first)", &s.Order)
	for {
		w.list("path", &s.Paths, func(j int) error { return w.problems(fmt.Sprintf("%s.paths[%d]", k, j)) })
		err := w.problems(k + ".paths")
		if err == nil {
			break
		}
		fmt.Fprintf(w.out, "  %v\n", err)
	}
	w.str(k+".exclude_file", "exclude file (relative to base_dir)", &s.ExcludeFile)
	snap := []string{"none", "btrfs"}
	if snap[w.choose("snapshot", snap, cmp.Or(s.Snapshot, "none"))] == "btrfs" {
		s.Snapshot = "btrfs"
	} else {
		s.Snapshot = ""
	}
	w.str(k+".pre_hook", "pre hook (relative to base_dir)", &s.PreHook)
	w.str(k+".post_hook", "post hook (relative to base_dir)", &s.PostHook)
	w.dur(k+".hook_timeout", "hook timeout", &s.HookTimeout)
	num(w, k+".sanity.min_files", "sanity: min files (0 = off)", &s.Sanity.MinFiles)
	num(w, k+".sanity.min_bytes", "sanity: min bytes (0 = off)", &s.Sanity.MinBytes)
	num(w, k+".sanity.max_shrink_pct", "sanity: max shrink % (0 = off)", &s.Sanity.MaxShrinkPct)
	if !w.yes("own retention (replaces the default)", s.Retention != nil) {
		s.Retention = nil
		return
	}
	if s.Retention == nil {
		r := w.c.Retention.Default
		s.Retention = &r
	}
	w.keep(k+".retention", s.Retention)
}

func (w *wiz) notify() {
	n := &w.c.Notify
	types := []string{"healthchecks", "none"}
	n.Type = types[w.choose("notifier", types, n.Type)]
	if n.Type == "none" {
		n.URLFile = ""
		return
	}
	if n.URLFile == "" {
		n.URLFile = "secrets/hc.url"
	}
	w.str("notify.url_file", "file under secrets/ with one \"<check> <ping-url>\" line per check (daily, seed, tripwire, verify, monthly)", &n.URLFile)
}

// crud runs an add/edit/delete menu over the items names returns.
func (w *wiz) crud(what string, names func() []string, add func(), edit, del func(i int)) {
	for {
		fmt.Fprintf(w.out, "%ss: %s\n", what, strings.Join(names(), ", "))
		switch k := w.menu("a) Add "+what, "e) Edit "+what, "d) Delete "+what, "q) Back"); k {
		case "a":
			add()
		case "e", "d":
			n := names()
			if len(n) == 0 {
				fmt.Fprintf(w.out, "  no %ss\n", what)
				continue
			}
			i := w.choose(what, n, "")
			if k == "e" {
				edit(i)
			} else {
				del(i)
			}
		case "q":
			return
		}
	}
}

// line prints the prompt and returns the next trimmed input line; blank means cur.
func (w *wiz) line(label, cur string) string {
	if cur != "" {
		fmt.Fprintf(w.out, "%s [%s]> ", label, cur)
	} else {
		fmt.Fprintf(w.out, "%s> ", label)
	}
	if !w.in.Scan() {
		err := w.in.Err()
		if err != nil {
			err = fmt.Errorf("read input: %w", err)
		} else {
			err = errEOF
		}
		panic(abort{err})
	}
	return cmp.Or(strings.TrimSpace(w.in.Text()), cur)
}

// field prompts until parse accepts the input and Validate reports nothing
// under key (skipped when key is empty).
func (w *wiz) field(key, label, cur string, parse func(string) error) {
	for {
		err := parse(w.line(label, cur))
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

func (w *wiz) yes(label string, cur bool) bool {
	def := "n"
	if cur {
		def = "y"
	}
	var v bool
	w.field("", label+" (y/n)", def, func(s string) error {
		switch strings.ToLower(s) {
		case "y", "yes":
			v = true
		case "n", "no":
			v = false
		default:
			return errors.New("answer y or n")
		}
		return nil
	})
	return v
}

// choose shows opts numbered and returns the index picked by number or name.
func (w *wiz) choose(label string, opts []string, cur string) int {
	for i, o := range opts {
		fmt.Fprintf(w.out, "%2d) %s\n", i+1, o)
	}
	var got int
	w.field("", label, cur, func(s string) error {
		// names first: repo names may be all digits
		if i := slices.Index(opts, s); i >= 0 {
			got = i
			return nil
		}
		if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(opts) {
			got = n - 1
			return nil
		}
		return fmt.Errorf("choose 1-%d", len(opts))
	})
	return got
}

// menu shows "k) label" items and returns the key picked.
func (w *wiz) menu(items ...string) string {
	keys := make([]string, len(items))
	for i, it := range items {
		fmt.Fprintln(w.out, it)
		keys[i] = it[:1]
	}
	var got string
	w.field("", strings.Join(keys, "/"), "", func(s string) error {
		if s = strings.ToLower(s); !slices.Contains(keys, s) {
			return fmt.Errorf("choose one of %s", strings.Join(keys, "/"))
		}
		got = s
		return nil
	})
	return got
}

// list reads one item per line until a blank line; a blank first line keeps
// *p and "-" clears it. check validates item i of *p.
func (w *wiz) list(label string, p *[]string, check func(i int) error) {
	fmt.Fprintf(w.out, "Enter %ss one per line; a blank line ends. Current: %s\n", label, strings.Join(*p, " "))
	old := *p
	var got []string
	for {
		s := w.line(fmt.Sprintf("%s %d", label, len(got)+1), "")
		switch {
		case s == "" && len(got) == 0:
			*p = old
			return
		case s == "":
			return
		case s == "-" && len(got) == 0:
			*p = nil
			return
		}
		*p = append(slices.Clip(got), s)
		if err := check(len(got)); err != nil {
			fmt.Fprintf(w.out, "  %v\n", err)
			*p = got
			continue
		}
		got = *p
	}
}
