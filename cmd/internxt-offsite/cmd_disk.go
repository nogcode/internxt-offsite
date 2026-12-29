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
	"github.com/nogcode/internxt-offsite/internal/transport"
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
	return codeErr("disk", diskAction(ctx, c, os.Stdout, dev, *dryRun, true))
}

// findAndLock finds the one disk with the label, then takes disk.lock. It tries
// once more a second later: status holds the lock for an instant to see if a copy runs.
func findAndLock(ctx context.Context, c *config.Config) (disk.Device, *schedule.Lock, error) {
	dev, err := disk.Find(ctx, c.Disk.Label)
	if err != nil {
		return dev, nil, err
	}
	lock, err := schedule.Hold(ctx, c.General.BaseDir, "disk", time.Second)
	return dev, lock, err
}

// diskRun is one copy to the disk dev, found and with disk.lock held.
type diskRun struct {
	c       *config.Config
	w       io.Writer
	dev     disk.Device
	dryRun  bool
	byHand  bool // the disk command, not run-due
	st      disk.State
	rec     disk.Record // the disk's, saved into st
	worst   int
	fails   []string
	failed  bool // something other than a cut went wrong: run-due must not try again on its own
	stopped bool // rsync was interrupted: the action stops
	copied  bool // the files are all on the disk; the scrub may still be cut
}

// diskAction copies the disk sets and cloud accounts to dev, makes the day
// snapshot, prunes, scrubs when due, and saves state/disk.json. It returns the exit code.
func diskAction(ctx context.Context, c *config.Config, w io.Writer, dev disk.Device, dryRun, byHand bool) int {
	base := c.General.BaseDir
	x := &diskRun{c: c, w: w, dev: dev, dryRun: dryRun, byHand: byHand}
	var err error
	if x.st, err = disk.ReadState(base); err != nil {
		x.fail(ctx, exitcode.Fail, "disk state", err)
		return x.worst
	}
	var n notify.Notifier
	rid := runID()
	if !dryRun {
		// a broken URL file must not cost the copy; the missing pings alert by themselves
		if n, err = newDiskNotifier(c.Notify, c.Disk.URLFile, base); err != nil {
			fmt.Fprintf(w, "WARN  alerts: %v; no alerts are sent this time\n", err)
		}
		x.st.Begin(c.Disk.Schedule, time.Now())
		x.warn("disk state", x.st.Save(base))
		if n != nil {
			x.warn("alerts", n.Start(ctx, notify.CheckDisk, rid))
		}
	}
	fmt.Fprintf(w, "START disk %s at %s\n", c.Disk.Name(dev.UUID), c.Disk.MountPoint)
	x.rec = x.st.Disks[dev.UUID]
	last := lastClean(x.st.Disks)
	x.copy(ctx)
	if x.rec.Damaged {
		x.fail(ctx, exitcode.Partial, "disk", disk.ErrDamaged)
	}
	if x.halted(ctx) && !x.copied {
		x.worst = exitcode.Fail // stopped by a signal: the cut set's 3 would read "finished, but with problems"
	}
	if dryRun {
		return x.worst
	}
	x.save(ctx, x.halted(ctx) && !x.failed)
	if n != nil { // also after a signal
		ctx := context.WithoutCancel(ctx)
		if x.copied && x.worst == exitcode.OK && last != dev.UUID {
			x.warn("alerts", n.Finish(ctx, notify.CheckRotation, runID(), exitcode.OK))
		}
		x.warn("alerts", n.Finish(ctx, notify.CheckDisk, rid, x.worst))
	}
	return x.worst
}

// save writes the outcome so far to state/disk.json; cut: run-due has to go on with it.
func (x *diskRun) save(ctx context.Context, cut bool) {
	if x.st.Disks == nil {
		x.st.Disks = map[string]disk.Record{}
	}
	x.st.Disks[x.dev.UUID] = x.rec
	x.st.LastFinish, x.st.LastResult, x.st.LastError, x.st.Cut = time.Now(), x.worst, strings.Join(x.fails, "\n"), cut
	if err := x.st.Save(x.c.General.BaseDir); err != nil {
		x.fail(ctx, exitcode.Fail, "disk state", err)
	}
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

// copy mounts the disk, copies, snapshots, prunes and scrubs; x.rec gets the outcome.
func (x *diskRun) copy(ctx context.Context) {
	d, base, mp := x.c.Disk, x.c.General.BaseDir, x.c.Disk.MountPoint
	mounted, err := disk.Mount(ctx, x.dev, mp, !x.dryRun)
	if mounted {
		defer func() { // after a signal too: ctx is done, the unmount is not
			if err := disk.Unmount(context.WithoutCancel(ctx), mp); err != nil {
				x.fail(ctx, exitcode.Fail, "unmount", err)
			}
		}()
	}
	if err == nil && !x.dryRun {
		err = disk.WriteRestore(mp)
	}
	if err == nil {
		var free, total int64
		if free, total, err = disk.Free(mp); err == nil && percent(free, total) < minFree {
			err = fmt.Errorf("only %s of the disk is free, under %d%%: nothing was copied and no snapshot was deleted to make room", transport.Size(free), minFree)
		}
	}
	if err != nil {
		x.fail(ctx, exitcode.Fail, "disk", err)
		return
	}

	r := &sets.Runner{BaseDir: base, Copy: "disk", DryRun: x.dryRun}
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
		dst := filepath.Join(mp, "data", "cloud", name, folder)
		err := disk.Cloud(ctx, filepath.Join(base, "bin", "rclone"), cloudConf(base), a, dst, d.CloudExclude, x.dryRun)
		if err != nil {
			x.fail(ctx, exitcode.Partial, "account "+a, err)
			continue
		}
		if x.dryRun {
			fmt.Fprintf(x.w, "OK    account %s\n", a)
			continue
		}
		files, bytes, err := disk.Count(ctx, dst)
		x.warn("account "+a+": count", err) // only status needs it
		if err == nil {
			setPart(&x.rec.Accounts, a, disk.Part{Time: time.Now(), Files: files, Bytes: bytes})
		}
		fmt.Fprintf(x.w, "OK    account %s: %d files, %s\n", a, files, transport.Size(bytes))
	}
	if x.dryRun || x.halted(ctx) {
		return
	}

	now, before := time.Now(), x.rec.LastCopy
	if err := disk.Snapshot(ctx, mp, now); err != nil {
		x.fail(ctx, exitcode.Fail, "snapshot", err)
	}
	if x.worst == exitcode.OK && !x.rec.Damaged { // a failure may be what a prune would make permanent
		deleted, err := disk.Prune(ctx, mp, d.Retention.Daily, d.Retention.Weekly, d.Retention.Monthly)
		if len(deleted) > 0 {
			fmt.Fprintf(x.w, "OK    prune: deleted the snapshots of %s\n", strings.Join(deleted, ", "))
		}
		if err != nil {
			x.fail(ctx, exitcode.Fail, "prune", err)
		}
	}
	if x.rec.Snapshots, err = disk.Snapshots(mp); err == nil {
		x.rec.Free, x.rec.Size, err = disk.Free(mp)
	}
	x.warn("disk", err) // only status needs them
	if x.halted(ctx) {
		return
	}
	x.copied = x.worst == exitcode.OK
	if x.copied && !x.rec.Damaged {
		x.rec.LastCopy = now
	}
	if !x.rec.ScrubDue(now, x.byHand) {
		return
	}
	if x.copied {
		x.save(ctx, true) // a crash in the hours of the scrub must not lose the copy
	}
	fmt.Fprintln(x.w, "START scrub: reading the whole disk to check it")
	damaged, err := disk.Scrub(ctx, mp)
	switch {
	case x.halted(ctx):
		fmt.Fprintln(x.w, "PAUSE scrub: stopped: the next copy goes on with it")
		return
	case err != nil:
		x.fail(ctx, exitcode.Partial, "scrub", err)
		return
	}
	x.rec.LastScrub, x.rec.Damaged = time.Now(), damaged
	if damaged {
		x.rec.LastCopy = before
		return
	}
	if x.copied {
		x.rec.LastCopy = now // also on a disk that was damaged until this scrub
	}
	fmt.Fprintln(x.w, "OK    scrub: no errors")
}

// set copies each path of s to data/nas<path>, between the set's Prepare and Finish.
func (x *diskRun) set(ctx context.Context, r *sets.Runner, s config.Set) {
	p, err := r.Prepare(ctx, s)
	if err != nil {
		x.fail(ctx, exitcode.Partial, "set "+s.Name, err)
		return
	}
	var errs []error
	part := disk.Part{}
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
		if err == nil {
			part.Files += st.Files
			part.Bytes += st.Bytes
			fmt.Fprintf(x.w, "OK    set %s, %s: %d files, %d written, %d deleted\n", s.Name, s.Paths[i], st.Files, st.Transferred, st.Deleted)
		}
	}
	copyErr := errors.Join(errs...)
	if err := errors.Join(copyErr, r.Finish(ctx, p, copyErr)); err != nil {
		x.fail(ctx, exitcode.Partial, "set "+s.Name, err)
		return
	}
	part.Time = time.Now()
	setPart(&x.rec.Sets, s.Name, part)
}

func setPart(m *map[string]disk.Part, name string, p disk.Part) {
	if *m == nil {
		*m = map[string]disk.Part{}
	}
	(*m)[name] = p
}

func (x *diskRun) halted(ctx context.Context) bool { return x.stopped || ctx.Err() != nil }

func (x *diskRun) fail(ctx context.Context, code int, name string, err error) {
	fmt.Fprintf(x.w, "FAIL  %s: %v\n", name, err)
	x.failed = x.failed || !x.halted(ctx)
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
	if !st.Due(c.Disk.Schedule, now, c.Schedule.MaxRetries) {
		return nil
	}
	dev, lock, err := findAndLock(ctx, c)
	if errors.Is(err, disk.ErrNone) || errors.Is(err, disk.ErrSeveral) || errors.Is(err, schedule.ErrBusy) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("disk: %w", err)
	}
	defer lock.Close()
	syncAlerts(ctx, c, w, false)
	return codeErr("disk", diskAction(ctx, c, w, dev, false, false))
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
