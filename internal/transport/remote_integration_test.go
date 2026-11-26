//go:build integration

// Run with make integration, or: go test -tags integration ./internal/transport/
package transport

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestRemoteRealRclone runs the pinned rclone against a throwaway "type = local" inxt remote.
func TestRemoteRealRclone(t *testing.T) {
	bin, err := filepath.Abs("../../.tools/bin/rclone")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip(".tools/bin/rclone missing: run make tools")
	}
	r := newRemote(t, "[inxt]\ntype = local\n")
	r.Rclone = bin
	t.Chdir(t.TempDir()) // a local remote's root "inxt:" is the working directory
	ctx := context.Background()
	u, err := r.Usage(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if u.Limit <= 0 || u.Used < 0 {
		t.Errorf("usage %+v", u)
	}
	if err := r.Ping(ctx); err != nil {
		t.Fatal(err)
	}
}
