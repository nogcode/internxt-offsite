package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/robfig/cron/v3"
)

const minFree = 5 // percent of the disk free, or nothing is copied

// cloudConf is the cloud accounts' rclone config; secrets/rclone.conf is the remote's session.
func cloudConf(base string) string { return filepath.Join(base, "secrets", "rclone-cloud.conf") }

var newDiskNotifier = notify.NewDisk // tests swap it

func cmdDisk(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("disk", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: disk [--dry-run]")
	}
	if c.Disk == nil {
		return usageError("disk: the config has no [disk] section")
	}
	ctx, stop := signalContext()
	defer stop()
	dev, lock, err := findAndLock(ctx, c)
	if errors.Is(err, schedule.ErrBusy) {
		return &exitcode.Error{Code: exitcode.Locked, Err: errors.New("disk: another disk copy or eject is running; try again when it ends")}
	}
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	defer lock.Close()
	return codeErr("disk", diskAction(ctx, c, os.Stdout, dev, *dryRun))
}

// findAndLock finds the one disk with the label, then takes disk.lock without waiting.
func findAndLock(ctx context.Context, c *config.Config) (disk.Device, *schedule.Lock, error) {
	dev, err := disk.Find(ctx, c.Disk.Label)
	if err != nil {
		return dev, nil, err
	}
	lock, err := schedule.Hold(ctx, c.General.BaseDir, "disk", 0)
	return dev, lock, err
}

// diskRun is one copy to the disk dev, found and with disk.lock held.
type diskRun struct {
	c       *config.Config
	w       io.Writer
	dev     disk.Device
	dryRun  bool
	worst   int
	fails   []string
	stopped bool // rsync was interrupted: the action stops
}

// diskAction copies the disk sets and cloud accounts to dev, makes the day
// snapshot, prunes, scrubs when due, and saves state/disk.json. It returns the exit code.
func diskAction(ctx context.Context, c *config.Config, w io.Writer, dev disk.Device, dryRun bool) int {
	base := c.General.BaseDir
	x := &diskRun{c: c, w: w, dev: dev, dryRun: dryRun}
	st, err := disk.ReadState(base)
	if err != nil {
		x.fail(exitcode.Fail, "disk state", err)
		return x.worst
	}
	var n notify.Notifier
	rid := runID()
	if !dryRun {
		// a broken URL file must not cost the copy; the missing pings alert by themselves
		if n, err = newDiskNotifier(c.Notify, c.Disk.URLFile, base); err != nil {
			fmt.Fprintf(w, "WARN  alerts: %v; no alerts are sent this time\n", err)
		}
		st.LastStart = time.Now()
		x.warn("disk state", st.Save(base))
		if n != nil {
			x.warn("alerts", n.Start(ctx, notify.CheckDisk, rid))
		}
	}
	what := "copy"
	if dryRun {
		what = "dry run, nothing is written"
	}
	fmt.Fprintf(w, "START disk %s at %s: %s\n", dev.UUID, c.Disk.MountPoint, what)
	rec := st.Disks[dev.UUID]
	x.copy(ctx, &rec)
	if rec.Damaged {
		x.fail(exitcode.Partial, "disk", disk.ErrDamaged)
	}
	if dryRun {
		return x.worst
	}
	end, last := time.Now(), lastClean(st.Disks)
	if x.worst == exitcode.OK {
		rec.LastCopy = end
	}
	if st.Disks == nil {
		st.Disks = map[string]disk.Record{}
	}
	st.Disks[dev.UUID] = rec
	st.LastFinish, st.LastResult, st.LastError = end, x.worst, strings.Join(x.fails, "\n")
	if err := st.Save(base); err != nil {
		x.fail(exitcode.Fail, "disk state", err)
	}
	if n != nil { // also after a signal
		ctx := context.WithoutCancel(ctx)
		if x.worst == exitcode.OK && last != dev.UUID {
			x.warn("alerts", n.Finish(ctx, notify.CheckRotation, runID(), exitcode.OK))
		}
		x.warn("alerts", n.Finish(ctx, notify.CheckDisk, rid, x.worst))
	}
	return x.worst
}

// lastClean is the UUID of the disk with the latest clean copy, "" for none.
func lastClean(disks map[string]disk.Record) string {
	var uuid string
	var at time.Time
	for u, r := range disks {
		if r.LastCopy.After(at) {
			uuid, at = u, r.LastCopy
		}
	}
	return uuid
}

// copy mounts the disk, copies, snapshots, prunes and scrubs; rec gets the scrub's outcome.
func (x *diskRun) copy(ctx context.Context, rec *disk.Record) {
	d, base, mp := x.c.Disk, x.c.General.BaseDir, x.c.Disk.MountPoint
	mounted, err := disk.Mount(ctx, x.dev, mp, !x.dryRun)
	if mounted {
		defer func() { // after a signal too: ctx is done, the unmount is not
			if err := disk.Unmount(context.WithoutCancel(ctx), mp); err != nil {
				x.fail(exitcode.Fail, "unmount", err)
			}
		}()
	}
	if err == nil && !x.dryRun {
		err = disk.WriteRestore(mp)
	}
	if err == nil {
		var pct int
		if pct, err = disk.Free(mp); err == nil && pct < minFree {
			err = fmt.Errorf("only %d%% of the disk is free, under %d%%: nothing was copied and no snapshot was deleted to make room", pct, minFree)
		}
	}
	if err != nil {
		x.fail(exitcode.Fail, "disk", err)
		return
	}

	r := &sets.Runner{BaseDir: base, Copy: "disk"}
	selected, _ := sets.Resolve(x.c, d.Sets...) // config checked the names
	for _, s := range selected {
		if x.halted(ctx) {
			return
		}
		x.set(ctx, r, s)
	}
	for _, a := range d.CloudAccounts {
		if x.halted(ctx) {
			return
		}
		name, folder, _ := strings.Cut(a, ":")
		err := disk.Cloud(ctx, filepath.Join(base, "bin", "rclone"), cloudConf(base), a, filepath.Join(mp, "data", "cloud", name, folder), d.CloudExclude, x.dryRun)
		if err != nil {
			x.fail(x.code(ctx), "account "+a, err)
			continue
		}
		fmt.Fprintf(x.w, "OK    account %s\n", a)
	}
	if x.dryRun || x.halted(ctx) {
		return
	}

	if err := disk.Snapshot(ctx, mp, time.Now()); err != nil {
		x.fail(exitcode.Fail, "snapshot", err)
	}
	if x.worst == exitcode.OK && !rec.Damaged { // a failure may be what a prune would make permanent
		deleted, err := disk.Prune(ctx, mp, d.Retention.Daily, d.Retention.Weekly, d.Retention.Monthly)
		if len(deleted) > 0 {
			fmt.Fprintf(x.w, "OK    prune: deleted the snapshots of %s\n", strings.Join(deleted, ", "))
		}
		if err != nil {
			x.fail(exitcode.Fail, "prune", err)
		}
	}
	if rec.ScrubDue(time.Now()) {
		fmt.Fprintln(x.w, "START scrub: reading the whole disk to check it")
		damaged, err := disk.Scrub(ctx, mp)
		if err != nil { // a cancelled scrub records nothing
			x.fail(x.code(ctx), "scrub", err)
			return
		}
		rec.LastScrub, rec.Damaged = time.Now(), damaged
		if !damaged {
			fmt.Fprintln(x.w, "OK    scrub: no errors")
		}
	}
}

// set copies each path of s to data/nas<path>, between the set's Prepare and Finish.
func (x *diskRun) set(ctx context.Context, r *sets.Runner, s config.Set) {
	p, err := r.Prepare(ctx, s)
	if err != nil {
		x.fail(x.code(ctx), "set "+s.Name, err)
		return
	}
	var errs []error
	var sum disk.Stats
	for i, src := range p.Paths {
		excludes, err := sets.RsyncExcludes(x.c.General.BaseDir, s, i)
		var st disk.Stats
		if err == nil {
			st, err = disk.Rsync(ctx, src, filepath.Join(x.c.Disk.MountPoint, "data", "nas", s.Paths[i]), excludes, x.dryRun)
		}
		if err == nil {
			err = st.MassChange()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.Paths[i], err))
		}
		if errors.Is(err, disk.ErrInterrupted) {
			x.stopped = true
			break
		}
		sum.Files, sum.Transferred, sum.Deleted = sum.Files+st.Files, sum.Transferred+st.Transferred, sum.Deleted+st.Deleted
	}
	copyErr := errors.Join(errs...)
	if err := errors.Join(copyErr, r.Finish(ctx, p, copyErr)); err != nil {
		x.fail(x.code(ctx), "set "+s.Name, err)
		return
	}
	fmt.Fprintf(x.w, "OK    set %s: %d files, %d written, %d deleted\n", s.Name, sum.Files, sum.Transferred, sum.Deleted)
}

func (x *diskRun) halted(ctx context.Context) bool { return x.stopped || ctx.Err() != nil }

// code is a set's or account's failure: 3, or 1 when a signal stopped the action.
func (x *diskRun) code(ctx context.Context) int {
	if x.halted(ctx) {
		return exitcode.Fail
	}
	return exitcode.Partial
}

func (x *diskRun) fail(code int, name string, err error) {
	fmt.Fprintf(x.w, "FAIL  %s: %v\n", name, err)
	x.worst = max(x.worst, code)
	x.fails = append(x.fails, name+": "+firstLine(err))
}

func (x *diskRun) warn(what string, err error) {
	if err != nil {
		fmt.Fprintf(x.w, "WARN  %s: %v\n", what, err)
	}
}

// tickDisk is run-due's disk half: the disk copy when its schedule says so
// and the disk is plugged in. No disk or a busy lock: nothing at all, and the
// copy stays due for the next tick.
func tickDisk(ctx context.Context, c *config.Config, w io.Writer, now time.Time) error {
	if c.DiskErr != nil { // the remote half ran; the missing disk ping alerts
		fmt.Fprintf(w, "WARN  disk: %s\n", strings.ReplaceAll(c.DiskErr.Error(), "\n", "; "))
		return nil
	}
	if c.Disk == nil || c.Disk.Schedule == "" {
		return nil
	}
	st, err := disk.ReadState(c.General.BaseDir)
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	sched, err := cron.ParseStandard(c.Disk.Schedule)
	if err != nil || sched.Next(st.LastStart).After(now) {
		return err
	}
	dev, lock, err := findAndLock(ctx, c)
	if errors.Is(err, disk.ErrNone) || errors.Is(err, disk.ErrSeveral) || errors.Is(err, schedule.ErrBusy) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	defer lock.Close()
	return codeErr("disk", diskAction(ctx, c, w, dev, false))
}

func cmdEject(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: eject")
	}
	if c.Disk == nil {
		return usageError("eject: the config has no [disk] section")
	}
	ctx, stop := signalContext()
	defer stop()
	dev, lock, err := findAndLock(ctx, c)
	if errors.Is(err, schedule.ErrBusy) {
		fmt.Println("WAIT  eject: a disk copy is running; the disk is ejected when it ends")
		lock, err = schedule.Hold(ctx, c.General.BaseDir, "disk", 24*time.Hour)
	}
	if err != nil {
		return fmt.Errorf("eject: %w", err)
	}
	defer lock.Close()
	if err := disk.Eject(ctx, dev, c.Disk.MountPoint); err != nil {
		return fmt.Errorf("eject: %w", err)
	}
	fmt.Println("OK    eject: the disk can be pulled out")
	return nil
}

// cmdRclone runs the tool's rclone on the cloud accounts' config, to look at
// them or to sync one by hand when the disk copy stops at --max-delete.
func cmdRclone(c *config.Config, args []string) error {
	base := c.General.BaseDir
	cmd := exec.Command(filepath.Join(base, "bin", "rclone"), append([]string{"--config", cloudConf(base)}, args...)...) //nolint:gosec // the tool's rclone, args from the operator
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
