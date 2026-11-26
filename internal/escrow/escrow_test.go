package escrow

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/NGarate/internxt-offsite/internal/config"
)

const (
	keyA          = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	resticMarker  = "RESTIC-PW-MARKER-7f3a"
	mnemonicWords = "MNEMONIC-MARKER-abandon ability able"
	codesMarker   = "RECOVERY-MARKER-1234 5678"
)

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
	writeFile(t, filepath.Join(b, "secrets/internxt.env"), "INXT_USER=a@example.invalid\n", 0o600)
	writeFile(t, filepath.Join(b, "etc/compose.yaml"), "name: internxt-offsite\n", 0o600)
	writeFile(t, filepath.Join(b, "proxy/entrypoint.sh"), "#!/bin/sh\n", 0o600)
	writeFile(t, filepath.Join(b, "secrets/rclone.conf"), "[inxt]\ntype = webdav\nuser = offsite\npass = OBSCURED\n", 0o600)
	writeFile(t, filepath.Join(b, "bin/rclone"), fakeRclone, 0o700)
	writeFile(t, filepath.Join(b, "bin/restic"), "#!/bin/sh\necho restic 0.19.1 compiled with go\n", 0o700)
	c := config.Default()
	c.General.BaseDir = b
	c.Proxy.Image = "internxt/webdav:v1.6.10@sha256:<digest>"
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Escrow.Recipients = recipients
	return c
}

// readerPrompt answers prompts with successive lines of r.
func readerPrompt(r io.Reader) Prompt {
	sc := bufio.NewScanner(r)
	return func(string) (string, error) {
		if !sc.Scan() {
			return "", io.ErrUnexpectedEOF
		}
		return sc.Text(), nil
	}
}

func answers() Prompt {
	return readerPrompt(strings.NewReader(strings.Join([]string{codesMarker, codesMarker, mnemonicWords, mnemonicWords}, "\n")))
}

func newID(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func export(t *testing.T, c *config.Config) string {
	t.Helper()
	path, sum, err := Export(context.Background(), c, "", answers())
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
		"RUNBOOK.txt", "deploy/compose.yaml", "deploy/entrypoint.sh", "rclone.conf",
		"repos/main/config", "repos/main/keys/" + keyA,
		"secrets/internxt.env", "secrets/mnemonic.txt", "secrets/recovery-codes.txt", "secrets/restic.pw",
		"versions.txt",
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

	// typed secrets exist nowhere on disk; no file secret reaches the output dir in plaintext
	root := filepath.Dir(c.General.BaseDir)
	scan(t, root, mnemonicWords, codesMarker)
	scan(t, filepath.Dir(path), resticMarker, "INXT_USER", "OBSCURED", "name: internxt-offsite")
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

func TestExportFailsBeforePrompting(t *testing.T) {
	id := newID(t)
	tests := []struct {
		name    string
		mutate  func(c *config.Config)
		wantErr string
	}{
		{"no recipients", func(c *config.Config) { c.Escrow.Recipients = nil }, "escrow.recipients is empty"},
		{"bad recipient", func(c *config.Config) { c.Escrow.Recipients = []string{"bogus"} }, "escrow.recipients[0]"},
		{"missing secret", func(c *config.Config) { os.Remove(filepath.Join(c.General.BaseDir, "secrets/restic.pw")) }, "restic.pw"},
		{"missing rclone.conf", func(c *config.Config) { os.Remove(filepath.Join(c.General.BaseDir, "secrets/rclone.conf")) }, "rclone.conf"},
		{"remote unreachable", func(c *config.Config) {
			writeFile(t, filepath.Join(c.General.BaseDir, "bin/rclone"), "#!/bin/sh\n[ \"$1\" = version ] && exit 0\necho refused >&2; exit 1\n", 0o700)
		}, "list keys"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fixture(t, id.Recipient().String())
			tt.mutate(c)
			asked := false
			_, _, err := Export(context.Background(), c, "", func(string) (string, error) { asked = true; return "x", nil })
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
			if asked {
				t.Error("prompted before a failure point")
			}
		})
	}
}

func TestAskTwice(t *testing.T) {
	tests := []struct {
		name, input, want, wantErr string
	}{
		{"match", "w1 w2\n w1 w2 \n", "w1 w2", ""},
		{"empty", "\n\n", "", "empty"},
		{"differ", "w1\nw2\n", "", "entries differ"},
		{"eof", "w1\n", "", "unexpected EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := askTwice(readerPrompt(strings.NewReader(tt.input)), "label")
			if tt.wantErr == "" && (err != nil || got != tt.want) {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestWithoutPass(t *testing.T) {
	tests := []struct{ in, want string }{
		{"[inxt]\nuser = offsite\npass = X\nurl = u\n", "[inxt]\nuser = offsite\nurl = u\n"},
		{"pass=X", ""},
		{"  pass = X\n", ""},
		{"[a]\npassword_command = keep\n", "[a]\npassword_command = keep\n"},
	}
	for _, tt := range tests {
		if got := string(withoutPass([]byte(tt.in))); got != tt.want {
			t.Errorf("withoutPass(%q) = %q, want %q", tt.in, got, tt.want)
		}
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
