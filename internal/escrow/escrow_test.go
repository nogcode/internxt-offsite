package escrow

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/nogcode/internxt-offsite/internal/config"
)

const (
	keyA         = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	resticMarker = "RESTIC-PW-MARKER-7f3a"
)

// confMarkers are planted in the fixture rclone.conf; none may reach the kit.
var confMarkers = []string{"EMAIL-MARKER@example.invalid", "PASS-MARKER-obscured", "MNEMONIC-MARKER-abandon", "TOKEN-MARKER-eyJhbGci"}

// fakeRclone answers lsf/cat read-only and fails on anything else, so a write or delete fails the test.
const fakeRclone = `#!/bin/sh
[ "$1" = version ] && { echo "rclone v1.76.0"; exit 0; }
[ -f "$RCLONE_CONFIG" ] || { echo "no RCLONE_CONFIG" >&2; exit 2; }
case "$1" in
lsf) echo "` + keyA + `"; exit 0;;
cat) echo "blob:$2"; exit 0;;
esac
echo "unexpected rclone $*" >&2
exit 9
`

func writeFile(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// fixture lays out a base_dir as installed and returns a config for it.
func fixture(t *testing.T, recipients ...string) *config.Config {
	t.Helper()
	b := filepath.Join(t.TempDir(), "base")
	writeFile(t, filepath.Join(b, "secrets/restic.pw"), resticMarker+"\n", 0o600)
	writeFile(t, filepath.Join(b, "secrets/rclone.conf"), fmt.Sprintf("[inxt]\ntype = internxt\nemail = %s\npass = %s\nmnemonic = %s\ntoken = {\"access_token\":\"%s\"}\n",
		confMarkers[0], confMarkers[1], confMarkers[2], confMarkers[3]), 0o600)
	writeFile(t, filepath.Join(b, "bin/rclone"), fakeRclone, 0o700)
	writeFile(t, filepath.Join(b, "bin/restic"), "#!/bin/sh\necho restic 0.19.1 compiled with go\n", 0o700)
	writeFile(t, filepath.Join(b, "etc/config.toml"), "# CONFIG-MARKER\n", 0o600)
	writeFile(t, filepath.Join(b, "etc/hooks/pre.sh"), "#!/bin/sh\n# HOOK-MARKER\n", 0o700)
	writeFile(t, filepath.Join(b, "etc/docs.exclude"), "EXCLUDE-MARKER\n", 0o600)
	writeFile(t, filepath.Join(b, "etc/rclone.conf.bak"), confMarkers[3], 0o600) // a stray file must stay out
	c := config.Default()
	c.Sets = []config.Set{ // the shared hook enters once
		{Name: "docs", PreHook: "etc/hooks/pre.sh", ExcludeFile: "etc/docs.exclude"},
		{Name: "photos", PreHook: "etc/hooks/./pre.sh"},
	}
	c.General.BaseDir = b
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Escrow.Recipients = recipients
	return c
}

func newID(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // the key type existing kits are sealed to
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func export(t *testing.T, c *config.Config) string {
	t.Helper()
	path, sum, err := Export(context.Background(), c, "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != sum {
		t.Errorf("returned sha256 %s, file has %s", sum, got)
	}
	return path
}

func openKit(t *testing.T, path string, ids ...age.Identity) ([]Member, error) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return Test(f, ids...)
}

func TestExportEachIdentityOpens(t *testing.T) {
	a, b := newID(t), newID(t)
	c := fixture(t, a.Recipient().String(), b.Recipient().String())
	path := export(t, c)

	if want := DefaultPath(c.General.BaseDir, time.Now()); path != want {
		t.Errorf("path %s, want %s", path, want)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("kit mode %v, want 0600", fi.Mode().Perm())
	}
	if latest, err := LatestKit(c.General.BaseDir); err != nil || latest != path {
		t.Errorf("LatestKit = %q, %v", latest, err)
	}

	wantNames := []string{
		"RUNBOOK.txt", "etc/config.toml", "etc/docs.exclude", "etc/hooks/pre.sh", "repos/main/config", "repos/main/keys/" + keyA, "secrets/restic.pw", "versions.txt",
	}
	for _, id := range []age.Identity{a, b} {
		ms, err := openKit(t, path, id)
		if err != nil {
			t.Fatalf("identity alone: %v", err)
		}
		var names []string
		for _, m := range ms {
			names = append(names, m.Name)
		}
		slices.Sort(names)
		if !slices.Equal(names, wantNames) {
			t.Errorf("members %q, want %q", names, wantNames)
		}
	}
	if _, err := openKit(t, path, newID(t)); err == nil {
		t.Error("a non-recipient identity opened the kit")
	}

	// the drill copy of the remote config and keys
	for p, want := range map[string]string{
		"config":       "blob:inxt:offsite/restic-main/config\n",
		"keys/" + keyA: "blob:inxt:offsite/restic-main/keys/" + keyA + "\n",
	} {
		got, err := os.ReadFile(filepath.Join(c.General.BaseDir, "state/escrow/main", p))
		if err != nil || string(got) != want {
			t.Errorf("state/escrow/main/%s = %q, %v; want %q", p, got, err, want)
		}
	}

	// no secret reaches the output dir in plaintext
	scan(t, filepath.Dir(path), append([]string{resticMarker}, confMarkers...)...)

	// the decrypted kit carries restic.pw and the settings, and nothing of rclone.conf
	plain := decrypt(t, path, a)
	for _, m := range []string{resticMarker, "CONFIG-MARKER", "HOOK-MARKER", "EXCLUDE-MARKER"} {
		if !bytes.Contains(plain, []byte(m)) {
			t.Errorf("kit lacks %q", m)
		}
	}
	for _, m := range append(confMarkers, "type = internxt") {
		if bytes.Contains(plain, []byte(m)) {
			t.Errorf("kit contains rclone.conf content %q", m)
		}
	}
}

// decrypt returns the concatenated plaintext of every kit member.
func decrypt(t *testing.T, path string, id age.Identity) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, err := age.Decrypt(f, id)
	if err != nil {
		t.Fatal(err)
	}
	var all bytes.Buffer
	tr := tar.NewReader(r)
	for {
		if _, err := tr.Next(); errors.Is(err, io.EOF) {
			return all.Bytes()
		} else if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(&all, tr); err != nil { //nolint:gosec // test kit
			t.Fatal(err)
		}
	}
}

func TestRunbook(t *testing.T) {
	for _, line := range strings.Split(runbook, "\n") {
		if strings.Count(line, `"`)%2 != 0 { // restic -o reads only the first line of a wrapped value
			t.Errorf("RUNBOOK.txt wraps a quoted string: %q", line)
		}
	}
	for _, w := range []string{"--exclude-xattr 'security.*'", "--append-only", "rclone config", "snapshots --host nas", "PATH", "--retry-lock 3h"} {
		if !strings.Contains(runbook, w) {
			t.Errorf("RUNBOOK.txt lacks %q", w)
		}
	}
}

func scan(t *testing.T, root string, markers ...string) {
	t.Helper()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range markers {
			if bytes.Contains(data, []byte(m)) {
				t.Errorf("%s contains plaintext %q", p, m)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestTamperedKitFails(t *testing.T) {
	a := newID(t)
	path := export(t, fixture(t, a.Recipient().String()))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int{20, len(data) / 2, len(data) - 1} { // header, payload, last chunk tag
		bad := slices.Clone(data)
		bad[off] ^= 1
		if _, err := Test(bytes.NewReader(bad), a); err == nil {
			t.Errorf("byte %d flipped: kit still opened", off)
		}
	}
	if _, err := Test(bytes.NewReader(data[:len(data)-100]), a); err == nil {
		t.Error("truncated kit opened")
	}
}

// sealed encrypts a hand-made tar of name/content pairs to id.
func sealed(t *testing.T, id *age.X25519Identity, files ...[2]string) []byte {
	t.Helper()
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f[0], Mode: 0o600, Size: int64(len(f[1])), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w, err := age.Encrypt(&out, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(tb.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestManifest(t *testing.T) {
	id := newID(t)
	h := func(s string) string { s2 := sha256.Sum256([]byte(s)); return hex.EncodeToString(s2[:]) }
	tests := []struct {
		name    string
		files   [][2]string
		wantErr string
	}{
		{"ok", [][2]string{{"a", "x"}, {Manifest, h("x") + "  a\n"}}, ""},
		{"hash mismatch", [][2]string{{"a", "y"}, {Manifest, h("x") + "  a\n"}}, "a: sha256 mismatch"},
		{"member not listed", [][2]string{{"a", "x"}, {"b", "z"}, {Manifest, h("x") + "  a\n"}}, "b: not in manifest"},
		{"listed member missing", [][2]string{{"a", "x"}, {Manifest, h("x") + "  a\n" + h("z") + "  b\n"}}, "b: in manifest, missing"},
		{"no manifest", [][2]string{{"a", "x"}}, "no " + Manifest},
		{"bad line", [][2]string{{"a", "x"}, {Manifest, "garbage\n"}}, "bad manifest line"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms, err := Test(bytes.NewReader(sealed(t, id, tt.files...)), id)
			if tt.wantErr == "" {
				if err != nil || len(ms) != 1 || ms[0].Name != "a" || ms[0].Size != 1 {
					t.Fatalf("got %v, %v", ms, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestExportFailsEarly(t *testing.T) {
	id := newID(t)
	tests := []struct {
		name    string
		mutate  func(c *config.Config)
		wantErr string
	}{
		{"no recipients", func(c *config.Config) { c.Escrow.Recipients = nil }, "recovery_kit.public_keys is empty"},
		{"bad recipient", func(c *config.Config) { c.Escrow.Recipients = []string{"bogus"} }, "recovery_kit.public_keys[0]"},
		{"missing secret", func(c *config.Config) { os.Remove(filepath.Join(c.General.BaseDir, "secrets/restic.pw")) }, "restic.pw"},
		{"missing rclone.conf", func(c *config.Config) { os.Remove(filepath.Join(c.General.BaseDir, "secrets/rclone.conf")) }, "secrets/rclone.conf: no such file"},
		{"the remote did not answer", func(c *config.Config) {
			writeFile(t, filepath.Join(c.General.BaseDir, "bin/rclone"), "#!/bin/sh\n[ \"$1\" = version ] && exit 0\necho refused >&2; exit 1\n", 0o700)
		}, "list keys"},
		{"login rejected", func(c *config.Config) {
			writeFile(t, filepath.Join(c.General.BaseDir, "bin/rclone"), "#!/bin/sh\n[ \"$1\" = version ] && exit 0\necho 'CRITICAL: refresh token: Unauthorized (status 401)' >&2; exit 1\n", 0o700)
		}, `list keys: rclone lsf: Internxt login failed: run "`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fixture(t, id.Recipient().String())
			tt.mutate(c)
			_, _, err := Export(context.Background(), c, "")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
			if _, err := os.Stat(filepath.Join(c.General.BaseDir, "state/escrow")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("state/escrow exists after an early failure: %v", err)
			}
		})
	}
}

// TestExportRcloneLimits: escrow's downloads carry the configured bandwidth and rate limits, as verify's do.
func TestExportRcloneLimits(t *testing.T) {
	c := fixture(t, newID(t).Recipient().String())
	c.Bandwidth.Timetable = "00:00,1M"
	bin := filepath.Join(c.General.BaseDir, "bin/rclone")
	writeFile(t, bin, strings.Replace(fakeRclone, "case", `echo "$*" >>"$0.log"`+"\ncase", 1), 0o700)
	export(t, c)
	b, err := os.ReadFile(bin + ".log")
	if err != nil {
		t.Fatal(err)
	}
	for l := range strings.Lines(string(b)) {
		if !strings.Contains(l, " --bwlimit 00:00,1M ") || !strings.Contains(l, " --tpslimit 3 ") {
			t.Errorf("rclone %s", l)
		}
	}
}

// A kit that fails to be written must leave the drill copy as it was, or the
// drill would vouch for a kit the owner does not hold.
func TestExportFailedWriteKeepsDrillCopy(t *testing.T) {
	id := newID(t)
	tests := []struct {
		name string
		out  func(t *testing.T) string
	}{
		{"output below a file", func(t *testing.T) string { // fails for root too
			f := filepath.Join(t.TempDir(), "file")
			writeFile(t, f, "", 0o600)
			return filepath.Join(f, "kit.tar.age")
		}},
		{"read-only output dir", func(t *testing.T) string {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			d := t.TempDir()
			if err := os.Chmod(d, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(d, 0o700) })
			return filepath.Join(d, "kit.tar.age")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fixture(t, id.Recipient().String())
			export(t, c)
			cfg := filepath.Join(c.General.BaseDir, "state/escrow/main/config")
			before, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			c.Repos["main"] = config.Repo{Remote: "offsite/moved"} // the fake remote now serves other bytes
			if _, _, err := Export(context.Background(), c, tt.out(t)); err == nil {
				t.Fatal("export succeeded")
			}
			if after, err := os.ReadFile(cfg); err != nil || !bytes.Equal(after, before) {
				t.Errorf("state/escrow/main/config = %q, %v; want %q", after, err, before)
			}
		})
	}
}

func TestExportDrillCopyFailsAfterKit(t *testing.T) {
	c := fixture(t, newID(t).Recipient().String())
	writeFile(t, filepath.Join(c.General.BaseDir, "state/escrow"), "", 0o600) // fails for root too
	path, _, err := Export(context.Background(), c, "")
	if err == nil || !strings.Contains(err.Error(), "written, but not the copy") {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("kit: %v", err)
	}
}

func TestParseIdentities(t *testing.T) {
	id := newID(t)
	tests := []struct {
		name, in string
		n        int
		wantErr  string
	}{
		{"native with comments", "# created\n\n" + id.String() + "\n", 1, ""},
		{"none", "# only comments\n", 0, "no identities"},
		{"garbage", "AGE-SECRET-KEY-1NOTAKEY\n", 0, "identity line 1"},
		{"bad plugin", "AGE-PLUGIN-YUBIKEY-1BAD\n", 0, "identity line 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ids, err := ParseIdentities(strings.NewReader(tt.in))
			if tt.wantErr == "" && (err != nil || len(ids) != tt.n) {
				t.Fatalf("got %d, %v", len(ids), err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}
