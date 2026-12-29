package main

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

func cmdDrill(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: restore-test")
	}
	return manualAction(c, "drill", drillAction)
}

// drillAction restores a sample of every set's latest snapshot to scratch,
// compares it with the source and compares each repo's config and keys with
// the escrow copy. Read-only remotely.
func drillAction(ctx context.Context, e *env) int {
	k := &checks{w: e.w, rep: e.report}
	for _, name := range slices.Sorted(maps.Keys(e.c.Repos)) {
		r, err := verify.New(e.c, name)
		if err != nil {
			k.report("restore-test repo "+name, "", err)
			continue
		}
		res, err := r.Drill(ctx, e.c.Sets)
		for _, d := range res {
			switch {
			case len(d.Mismatches) > 0: // reported through err below
			case d.Compared == 0:
				k.report("restore-test set "+d.Set, "", fmt.Errorf("nothing compared: %d skipped; check restore_test_max_bytes and the source", d.Skipped))
			default:
				k.report("restore-test set "+d.Set, fmt.Sprintf("snapshot %s: %d files equal the source, %d skipped (changed or not in the snapshot)", engine.ShortID(d.Snapshot), d.Compared, d.Skipped), nil)
			}
		}
		if err != nil {
			k.report("restore-test repo "+name, "", err)
			if aborts(ctx, err) {
				return k.worst
			}
		}
		had, err := r.CompareEscrow(ctx)
		if err == nil && !had {
			k.note("WARN", "recovery kit "+name, "no recovery kit yet: run recovery-kit create")
			continue
		}
		if !k.report("recovery kit "+name, "repo config and keys equal the last kit", err) && aborts(ctx, err) {
			return k.worst
		}
	}
	return k.worst
}
