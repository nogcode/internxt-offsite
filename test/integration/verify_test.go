//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// Nothing is forgotten until every batch is uploaded, every pack read back and the last verify passed;
// corruption on the remote fails verify, and so holds the deletes until the packs are whole again.
func TestCorruptOrUnprovenRepoHoldsDeletes(t *testing.T) {
	t.Parallel()
	x := newSeeded(t, "[verify]\nfull_reread_repos = [\"crit\"]\n") // the reread covers every pack, not a share
	x.expect(exitcode.OK, "verify")
	x.expect(exitcode.OK, "forget") // one snapshot: nothing to remove, only the gates decide
	for _, proof := range []string{"seed/crit.json", "verified-packs-crit.txt"} {
		p := x.path("state/" + proof)
		if err := os.Rename(p, p+".away"); err != nil {
			t.Fatal(err)
		}
		x.expect(exitcode.Fail, "forget")
		if err := os.Rename(p+".away", p); err != nil {
			t.Fatal(err)
		}
	}

	packs := x.packs()
	slices.SortFunc(packs, func(a, b string) int { return len(readFile(t, b)) - len(readFile(t, a)) })
	flip, trunc := packs[0], packs[1] // file data, which the structure check does not read, and the tree
	whole := map[string]string{flip: readFile(t, flip), trunc: readFile(t, trunc)}
	b := []byte(whole[flip])
	b[len(b)/2] ^= 0xff
	runWrite(t, flip, string(b), 0o600)

	// already read back once: only the reread sees it, and the log names it
	if out := x.expect(exitcode.Fail, "verify"); !strings.Contains(out, filepath.Base(flip)) {
		t.Errorf("verify does not name the corrupt pack %s", filepath.Base(flip))
	}
	if r, _ := x.report(); r.Verify.ReadBack != 0 || r.Verify.Mismatches != 0 {
		t.Fatalf("verify figures %+v, want nothing read back twice", r.Verify)
	}
	x.expect(exitcode.Fail, "forget")
	if r, _ := x.report(); r.Error == "" {
		t.Error("the report of a refused forget has no reason for status to show")
	}

	// not read back yet: the read-back finds both and records neither
	verified := x.path("state/verified-packs-crit.txt")
	if err := os.Remove(verified); err != nil {
		t.Fatal(err)
	}
	runWrite(t, trunc, whole[trunc][:len(whole[trunc])/2], 0o600)
	x.expect(exitcode.Fail, "verify")
	if r, _ := x.report(); r.Verify.Mismatches != 2 || r.Verify.Unverified != 2 {
		t.Fatalf("verify figures %+v, want 2 mismatches", r.Verify)
	}
	for p, data := range whole {
		if strings.Contains(readFile(t, verified), filepath.Base(p)) {
			t.Errorf("corrupt pack %s is on record as verified", filepath.Base(p))
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("verify deleted a corrupt pack: %v", err)
		}
		runWrite(t, p, data, 0o600) // the owner's repair
	}

	x.expect(exitcode.OK, "verify")
	if r, _ := x.report(); r.Verify.Mismatches != 0 || r.Verify.Unverified != 0 {
		t.Fatalf("verify figures after the repair %+v, want all verified", r.Verify)
	}
	x.expect(exitcode.OK, "forget")
}
