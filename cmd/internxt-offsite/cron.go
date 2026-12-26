package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/nogcode/internxt-offsite/internal/hooks"
	"github.com/nogcode/internxt-offsite/internal/state"
)

const every15 = "*/15 * * * * "

// cronSystem is where this machine keeps its tasks; tests swap it.
type cronSystem struct {
	etc, spool, proc string
	root             bool
	inMemory         func(path string) bool // a reboot loses path
}

var cronSys = cronSystem{etc: "/etc", spool: "/var/spool/cron", proc: "/proc", root: os.Geteuid() == 0, inMemory: inMemory}

// tickCommand is what the scheduler runs: run-due with a fixed PATH (btrfs, and docker for hooks), output kept in logs/tick.log.
// shortcut: logs/tick.log is not rotated (a tick with nothing due, or the lock held, prints nothing); add rotation if it ever grows large.
func tickCommand(base string) string {
	return fmt.Sprintf("PATH=%s %s -c %s run-due >> %s 2>&1", hooks.MinimalPath,
		filepath.Join(base, "bin", "internxt-offsite"), filepath.Join(base, "etc", "config.toml"), filepath.Join(base, "logs", "tick.log"))
}

// daemon is the name of the running cron, "" for none.
func (s cronSystem) daemon() string {
	ns, _ := os.Readlink(filepath.Join(s.proc, "self/ns/pid"))
	comms, _ := filepath.Glob(filepath.Join(s.proc, "[0-9]*", "comm"))
	for _, p := range comms {
		b, _ := os.ReadFile(p) //nolint:gosec // /proc
		name := strings.TrimSpace(string(b))
		if name != "cron" && name != "crond" {
			continue
		}
		if n, _ := os.Readlink(filepath.Join(filepath.Dir(p), "ns/pid")); n == ns { // not the cron of a container
			return name
		}
	}
	return ""
}

// systemFile is our file in cron.d, "" where it would not run or not last: busybox does not
// read that folder, dcron takes the user of the line for the command, and some NAS keep /etc in memory.
func (s cronSystem) systemFile(ctx context.Context) string {
	dir := filepath.Join(s.etc, "cron.d")
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() || !s.root || s.inMemory(dir) {
		return ""
	}
	switch s.daemon() {
	case "cron": // Debian, Ubuntu
	case "crond":
		if out, _ := exec.CommandContext(ctx, "crontab", "-V").CombinedOutput(); !bytes.Contains(out, []byte("cronie")) {
			return ""
		}
	default:
		return ""
	}
	return filepath.Join(dir, "internxt-offsite")
}

// bootTable is the file some NAS rebuild root's crontab from at boot, "" for none.
func (s cronSystem) bootTable() string {
	for _, f := range []string{"config/crontab", "crontabs/root"} { // QTS; busybox, TOS before 7
		p, err := filepath.EvalSymlinks(filepath.Join(s.etc, f))
		if err == nil && s.root && !s.inMemory(p) {
			return p
		}
	}
	return ""
}

func inMemory(path string) bool {
	const tmpfs, ramfs = 0x01021994, 0x858458f6
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return false
	}
	t := uint32(st.Type) //nolint:gosec // the magic number has 32 bits
	return t == tmpfs || t == ramfs
}

// systemText is what systemFile holds.
func systemText(base string) (string, error) {
	root, err := user.LookupId("0") // a NAS may name it otherwise, and cron skips a line with an unknown user
	if err != nil {
		return "", err
	}
	return "# written by internxt-offsite setup and doctor --fix\n" + every15 + root.Username + " " + tickCommand(base) + "\n", nil
}

// addTask schedules run-due where this machine's cron reads it and, if there is such a place, keeps it at a reboot.
func addTask(ctx context.Context, base string) error {
	line := every15 + tickCommand(base)
	if err := writeTask(ctx, base, line); err != nil {
		return fmt.Errorf("run-due may not be scheduled: %w. Add it to the NAS's own task scheduler, as root, every 15 minutes:\n    %s", err, tickCommand(base))
	}
	return nil
}

func writeTask(ctx context.Context, base, line string) error {
	if path := cronSys.systemFile(ctx); path != "" {
		text, err := systemText(base)
		if err == nil {
			err = state.WriteFile(path, []byte(text))
		}
		if err != nil {
			return err
		}
		// after the write: two tasks for a moment, never none (the locks keep them apart)
		if err := addCron(ctx, ""); err != nil && !errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("%s is written, but the crontab may still hold the earlier line: %w", path, err)
		}
		return nil
	}
	if path := cronSys.bootTable(); path != "" {
		cur, err := os.ReadFile(path) //nolint:gosec // fixed names
		if err != nil {
			return err
		}
		if want := withTask(string(cur), line); want != string(cur) {
			if err := state.WriteFile(path, []byte(want)); err != nil {
				return err
			}
		}
	}
	return addCron(ctx, line)
}

// doctorTask warns when cron does not start run-due, or will not after a reboot.
func doctorTask(ctx context.Context, k *checks, base string) {
	if !cronSys.root { // cannot see root's tasks
		return
	}
	const other = ", unless another task scheduler starts it"
	where := ""
	if path := cronSys.systemFile(ctx); path != "" {
		want, err := systemText(base)
		if got, _ := os.ReadFile(path); err == nil && string(got) == want { //nolint:gosec // fixed name
			where = path
		}
	}
	if where == "" {
		if cur, err := crontab(ctx); err == nil && hasTask(cur, base) {
			where = "root's crontab"
		}
	}
	boot := false
	if p := cronSys.bootTable(); p != "" {
		cur, _ := os.ReadFile(p) //nolint:gosec // fixed names
		boot = hasTask(string(cur), base)
	}
	switch {
	case where == "":
		k.note("WARN", "schedule", "cron does not start run-due: run doctor --fix"+other)
	case cronSys.daemon() == "":
		k.note("WARN", "schedule", where+" has run-due, but no cron is running: start it, or use the NAS's own task scheduler"+other)
	case where == "root's crontab" && cronSys.inMemory(cronSys.spool) && !boot:
		fix := "run doctor --fix"
		if cronSys.systemFile(ctx) == "" && cronSys.bootTable() == "" {
			fix = "add this to the NAS's own task scheduler, as root, every 15 minutes: " + tickCommand(base)
		}
		k.note("WARN", "schedule", "a reboot loses root's crontab, which starts run-due: "+fix)
	default:
		k.report("schedule", where+" starts run-due every 15 minutes", nil)
	}
}

// isTask reports whether a crontab line is a run-due (tick in 0.4.0) of an internxt-offsite under base ("" for any).
func isTask(l, base string) bool {
	return !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.Contains(l, base+"/bin/internxt-offsite ") &&
		(strings.Contains(l, " run-due") || strings.Contains(l, " tick"))
}

func hasTask(table, base string) bool {
	for l := range strings.Lines(table) {
		if isTask(l, base) {
			return true
		}
	}
	return false
}

// withTask is table with line, if any, in place of every earlier task of ours (an install moved or copied).
func withTask(table, line string) string {
	var b strings.Builder
	for l := range strings.Lines(table) {
		if isTask(l, "") {
			continue
		}
		b.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			b.WriteString("\n")
		}
	}
	if line != "" {
		b.WriteString(line + "\n")
	}
	return b.String()
}

// crontab is the user's table, "" for none.
func crontab(ctx context.Context) (string, error) {
	cur, err := exec.CommandContext(ctx, "crontab", "-l").Output()
	var ee *exec.ExitError
	// only a missing table is empty: cron, cronie say "no crontab for", busybox "can't open 'root': No such file or directory"
	if errors.As(err, &ee) && (bytes.Contains(ee.Stderr, []byte("no crontab")) || bytes.Contains(ee.Stderr, []byte("No such file"))) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("crontab -l: %w", err)
	}
	return string(cur), nil
}

// addCron gives the crontab line, if any, in place of our earlier ones.
func addCron(ctx context.Context, line string) error {
	cur, err := crontab(ctx)
	if err != nil {
		return err // never rewrite a crontab that could not be read
	}
	want := withTask(cur, line)
	if want == cur {
		return nil
	}
	cmd := exec.CommandContext(ctx, "crontab", "-")
	cmd.Stdin = strings.NewReader(want)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("crontab: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
