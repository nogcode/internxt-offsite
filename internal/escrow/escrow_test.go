package escrow

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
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
	"github.com/nogcode/internxt-offsite/internal/exitcode"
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

func TestExportEachIdentityOpensTheKit(t *testing.T) {
	a, b := newID(t), newID(t)
	c := fixture(t, a.Recipient().String(), b.Recipient().String())
	writeFile(t, DefaultPath(c.General.BaseDir, time.Unix(0, 0)), "an older kit", 0o600)
	path := export(t, c)

	if latest, err := LatestKit(c.General.BaseDir); err != nil || latest != path {
		t.Errorf("LatestKit = %q, %v; want the new one, %s", latest, err, path)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("kit mode %v, want 0600", fi.Mode().Perm())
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
}

func TestExportKeepsSecretsInsideTheKitAndTheLoginOut(t *testing.T) {
	id := newID(t)
	path := export(t, fixture(t, id.Recipient().String()))

	scan(t, filepath.Dir(path), append([]string{resticMarker}, confMarkers...)...)

	plain := decrypt(t, path, id)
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

func TestExportSavesTheDrillCopy(t *testing.T) {
	c := fixture(t, newID(t).Recipient().String())
	stale := filepath.Join(c.General.BaseDir, "state/escrow/main/keys/removed")
	writeFile(t, stale, "", 0o600)
	export(t, c)
	for _, p := range []string{"config", "keys/" + keyA} {
		want := "blob:inxt:offsite/restic-main/" + p + "\n"
		got, err := os.ReadFile(filepath.Join(c.General.BaseDir, "state/escrow/main", p))
		if err != nil || string(got) != want {
			t.Errorf("state/escrow/main/%s = %q, %v; want %q", p, got, err, want)
		}
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a key no longer in the repo stays in the drill copy: %v", err)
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

func TestTamperedKitDoesNotOpen(t *testing.T) {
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

func TestKitMustMatchItsManifest(t *testing.T) {
	id := newID(t)
	line := func(name, data string) string { return fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(data)), name) }
	tests := []struct {
		name    string
		files   [][2]string
		wantErr bool
	}{
		{"ok", [][2]string{{"a", "x"}, {Manifest, line("a", "x")}}, false},
		{"hash mismatch", [][2]string{{"a", "y"}, {Manifest, line("a", "x")}}, true},
		{"member not listed", [][2]string{{"a", "x"}, {"b", "z"}, {Manifest, line("a", "x")}}, true},
		{"listed member missing", [][2]string{{"a", "x"}, {Manifest, line("a", "x") + line("b", "z")}}, true},
		{"no manifest", [][2]string{{"a", "x"}}, true},
		{"bad line", [][2]string{{"a", "x"}, {Manifest, line("a", "x") + "garbage\n"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ms, err := Test(bytes.NewReader(sealed(t, id, tt.files...)), id)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err %v, want error %v", err, tt.wantErr)
			}
			if err == nil && (len(ms) != 1 || ms[0].Name != "a" || ms[0].Size != 1) {
				t.Errorf("members %v", ms)
			}
		})
	}
}

func TestExportFailsBeforeWritingAnything(t *testing.T) {
	id := newID(t)
	remove := func(name string) func(*testing.T, *config.Config) {
		return func(t *testing.T, c *config.Config) {
			if err := os.Remove(filepath.Join(c.General.BaseDir, name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rclone := func(script string) func(*testing.T, *config.Config) {
		return func(t *testing.T, c *config.Config) {
			writeFile(t, filepath.Join(c.General.BaseDir, "bin/rclone"), "#!/bin/sh\n[ \"$1\" = version ] && exit 0\n"+script+"\n", 0o700)
		}
	}
	tests := []struct {
		name     string
		breakIt  func(*testing.T, *config.Config)
		wantCode int
	}{
		{"no recipients", func(_ *testing.T, c *config.Config) { c.Escrow.Recipients = nil }, exitcode.Fail},
		{"bad recipient", func(_ *testing.T, c *config.Config) { c.Escrow.Recipients = append(c.Escrow.Recipients, "bogus") }, exitcode.Fail},
		{"missing restic.pw", remove("secrets/restic.pw"), exitcode.Fail},
		{"missing rclone.conf", remove("secrets/rclone.conf"), exitcode.Fail},
		{"no network", rclone("echo 'dial tcp: connection refused' >&2; exit 1"), exitcode.Transport},
		{"login rejected", rclone("echo 'CRITICAL: refresh token: Unauthorized (status 401)' >&2; exit 1"), exitcode.Auth},
		// a kit without every key opens no backup
		{"repo without keys", rclone("[ $1 = lsf ] || echo blob"), exitcode.Fail},
		{"a key that cannot be read", rclone("case $1$2 in lsf*) echo " + keyA + ";; */config) echo blob;; *) exit 1;; esac"), exitcode.Transport},
		{"a key named like a path", rclone("[ $1 = lsf ] && echo ../../../bin/restic || echo blob"), exitcode.Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fixture(t, id.Recipient().String())
			tt.breakIt(t, c)
			if _, _, err := Export(context.Background(), c, ""); err == nil || exitcode.Code(err) != tt.wantCode {
				t.Fatalf("exit %d (%v), want %d", exitcode.Code(err), err, tt.wantCode)
			}
			for _, d := range []string{"escrow", "state/escrow"} {
				if _, err := os.Stat(filepath.Join(c.General.BaseDir, d)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s exists after an early failure: %v", d, err)
				}
			}
		})
	}
}

// Escrow's downloads carry the configured bandwidth and rate limits, as verify's do.
func TestExportDownloadsWithinTheConfiguredLimits(t *testing.T) {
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
		if !strings.Contains(l, " --bwlimit 00:00,1M ") || !strings.Contains(l, " --tpslimit ") {
			t.Errorf("rclone %s", l)
		}
	}
}

// A kit that fails to be written must leave the drill copy as it was, or the
// drill would vouch for a kit the owner does not hold.
func TestExportFailedWriteKeepsDrillCopy(t *testing.T) {
	c := fixture(t, newID(t).Recipient().String())
	export(t, c)
	cfg := filepath.Join(c.General.BaseDir, "state/escrow/main/config")
	before, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c.Repos["main"] = config.Repo{Remote: "offsite/moved"} // the fake remote now serves other bytes
	belowAFile := filepath.Join(cfg, "kit.tar.age")        // fails for root too
	if _, _, err := Export(context.Background(), c, belowAFile); err == nil {
		t.Fatal("export succeeded")
	}
	if after, err := os.ReadFile(cfg); err != nil || !bytes.Equal(after, before) {
		t.Errorf("state/escrow/main/config = %q, %v; want %q", after, err, before)
	}
}

func TestExportDrillCopyFailureStillReturnsTheKit(t *testing.T) {
	id := newID(t)
	c := fixture(t, id.Recipient().String())
	writeFile(t, filepath.Join(c.General.BaseDir, "state/escrow"), "", 0o600) // fails for root too
	path, _, err := Export(context.Background(), c, "")
	if err == nil {
		t.Fatal("want an error")
	}
	if _, err := openKit(t, path, id); err != nil {
		t.Errorf("kit: %v", err)
	}
}

func TestParseIdentities(t *testing.T) {
	a, b := newID(t).String(), newID(t).String()
	for _, tt := range []struct {
		name, in string
		want     int // 0: an error
	}{
		{"native with comments", "# created\n\n" + a + "\n" + b + "\n", 2},
		{"none", "# only comments\n", 0},
		{"garbage", a + "\nAGE-SECRET-KEY-1NOTAKEY\n", 0},
		{"bad plugin", a + "\nAGE-PLUGIN-YUBIKEY-1BAD\n", 0},
	} {
		ids, err := ParseIdentities(strings.NewReader(tt.in))
		if len(ids) != tt.want || (err != nil) != (tt.want == 0) {
			t.Errorf("%s: %d identities, %v; want %d", tt.name, len(ids), err, tt.want)
		}
	}
}
