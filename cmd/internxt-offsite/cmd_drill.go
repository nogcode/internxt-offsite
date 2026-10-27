package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/verify"
)

func cmdDrill(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: drill")
	}
	return manualAction(c, "drill", drillAction)
}

// drillAction restores a sample of every set's latest snapshot to scratch,
// compares it with the source and compares each repo's config and keys with
// the escrow copy. Read-only remotely.
func drillAction(ctx context.Context, e *env) int {
	k := &checks{w: e.w}
	now := time.Now()
	for _, name := range slices.Sorted(maps.Keys(e.c.Repos)) {
		r, err := verify.New(e.c, name)
		if err != nil {
			k.report("drill repo "+name, "", err)
			continue
		}
		res, err := r.Drill(ctx, e.c.Sets, now)
		for _, d := range res {
			if len(d.Mismatches) == 0 {
				k.report("drill set "+d.Set, fmt.Sprintf("snapshot %s: %d files equal the source, %d skipped (changed or not in the snapshot)", d.Snapshot[:min(8, len(d.Snapshot))], d.Compared, d.Skipped), nil)
			}
		}
		if err != nil {
			k.report("drill repo "+name, "", err)
			if aborts(ctx, err) {
				return k.worst
			}
		}
		had, err := r.CompareEscrow(ctx)
		if err == nil && !had {
			k.note("WARN", "escrow "+name, "no escrow copy to compare: run escrow export")
			continue
		}
		if !k.report("escrow "+name, "config and keys equal the escrow copy", err) && aborts(ctx, err) {
			return k.worst
		}
	}
	return k.worst
}
