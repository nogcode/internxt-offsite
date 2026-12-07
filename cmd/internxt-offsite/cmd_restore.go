package main

import (
	"os"
	"path/filepath"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/wizard"
)

// cmdRestore opens the restore browser under the run lock, like every manual
// action: restic's lock would make a verify or prune started meanwhile fail.
// Read-only remotely; it writes only below <base_dir>/restore.
func cmdRestore(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: restore")
	}
	lock, err := schedule.Acquire(c.General.BaseDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signalContext()
	defer stop()
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return err
	}
	src := wizard.Source{Repos: map[string]wizard.Repo{}, Dir: filepath.Join(c.General.BaseDir, "restore")}
	if err := os.MkdirAll(src.Dir, 0o700); err != nil { // restored plaintext: private like the rest of base_dir
		return err
	}
	for _, s := range c.Sets {
		e, err := engine.New(c, s.Repo)
		if err != nil {
			return err
		}
		src.Sets, src.Repos[s.Name] = append(src.Sets, s.Name), e
	}
	return wizard.Restore(ctx, os.Stdin, os.Stdout, src)
}
