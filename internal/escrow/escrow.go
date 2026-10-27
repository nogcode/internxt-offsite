// Package escrow builds the age-encrypted key escrow kit (ADR-002 §13) and
// tests that an identity opens it. Plaintext only ever lives in memory.
package escrow

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/plugin"
	"golang.org/x/term"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/state"
)

// Manifest is the last kit member: "<sha256>  <name>" lines (sha256sum format) for every other member.
const Manifest = "MANIFEST.sha256"

// Prompt reads one line the operator types; it must not echo.
type Prompt func(label string) (string, error)

// Member is one file inside a kit.
type Member struct {
	Name   string
	Size   int64
	SHA256 string
}

var ui = plugin.NewTerminalUI(
	func(f string, v ...any) { fmt.Fprintf(os.Stderr, f+"\n", v...) },
	func(f string, v ...any) { fmt.Fprintf(os.Stderr, "warning: "+f+"\n", v...) },
)

// DefaultPath is <base_dir>/escrow/kit-<date>.tar.age.
func DefaultPath(baseDir string, now time.Time) string {
	return filepath.Join(baseDir, "escrow", "kit-"+now.Format("2006-01-02")+".tar.age")
}

// Export builds the kit for c, encrypts it to every escrow.recipients and
// writes it to out (DefaultPath when empty) with mode 0600. It saves each
// repo's remote config and keys/* to state/escrow/<repo>/ for the drill, and
// prompts for the secrets that exist nowhere on the NAS last, after every
// other failure point. It returns the written path and its sha256.
func Export(ctx context.Context, c *config.Config, out string, prompt Prompt) (path, sum string, err error) {
	recips, err := recipients(c.Escrow.Recipients)
	if err != nil {
		return "", "", err
	}
	b := c.General.BaseDir
	var members []file
	for _, f := range []struct{ name, src string }{
		{"secrets/restic.pw", "secrets/restic.pw"},
		{"secrets/internxt.env", "secrets/internxt.env"},
		{"deploy/compose.yaml", "etc/compose.yaml"},
		{"deploy/entrypoint.sh", "proxy/entrypoint.sh"},
	} {
		data, err := os.ReadFile(filepath.Join(b, f.src)) //nolint:gosec // fixed names under base_dir
		if err != nil {
			return "", "", fmt.Errorf("escrow: %w", err)
		}
		members = append(members, file{f.name, data})
	}
	conf, err := os.ReadFile(filepath.Join(state.Dir(b), "rclone.conf"))
	if err != nil {
		return "", "", fmt.Errorf("escrow: %w", err)
	}
	members = append(members, file{"rclone.conf", withoutPass(conf)})

	versions, err := versionsText(ctx, c)
	if err != nil {
		return "", "", err
	}
	members = append(members, file{"versions.txt", versions}, file{"RUNBOOK.txt", []byte(runbook)})

	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		files, err := fetchRepo(ctx, b, name, c.Repos[name].Remote)
		if err != nil {
			return "", "", err
		}
		members = append(members, files...)
	}

	for _, p := range []struct{ name, label string }{
		{"secrets/recovery-codes.txt", "Internxt 2FA recovery codes (one line)"},
		{"secrets/mnemonic.txt", "Internxt account mnemonic (web app export, never whoami)"},
	} {
		v, err := askTwice(prompt, p.label)
		if err != nil {
			return "", "", err
		}
		members = append(members, file{p.name, []byte(v + "\n")})
	}

	kit, err := archive(members)
	if err != nil {
		return "", "", err
	}
	if out == "" {
		out = DefaultPath(b, time.Now())
	}
	sum, err = writeEncrypted(out, kit, recips)
	return out, sum, err
}

type file struct {
	name string
	data []byte
}

// recipients parses native age recipients and plugin ones (age1yubikey1...),
// and checks each plugin binary is on PATH before anyone types a secret.
func recipients(ss []string) ([]age.Recipient, error) {
	if len(ss) == 0 {
		return nil, errors.New("escrow: escrow.recipients is empty")
	}
	var rs []age.Recipient
	for i, s := range ss {
		if native, err := age.ParseRecipients(strings.NewReader(s)); err == nil {
			rs = append(rs, native...)
			continue
		}
		r, err := plugin.NewRecipient(s, ui)
		if err != nil {
			return nil, fmt.Errorf("escrow.recipients[%d]: %w", i, err)
		}
		if _, err := exec.LookPath("age-plugin-" + r.Name()); err != nil {
			return nil, fmt.Errorf("escrow.recipients[%d]: %w", i, err)
		}
		rs = append(rs, r)
	}
	return rs, nil
}

var passLine = regexp.MustCompile(`(?m)^\s*pass\s*=.*\n?`)

func withoutPass(conf []byte) []byte { return passLine.ReplaceAll(conf, nil) }

// askTwice guards against typos the operator cannot see.
func askTwice(prompt Prompt, label string) (string, error) {
	a, err := prompt(label)
	if err != nil {
		return "", fmt.Errorf("escrow: %s: %w", label, err)
	}
	a = strings.TrimSpace(a)
	if a == "" {
		return "", fmt.Errorf("escrow: %s: empty", label)
	}
	b, err := prompt(label + " (again)")
	if err != nil {
		return "", fmt.Errorf("escrow: %s: %w", label, err)
	}
	if strings.TrimSpace(b) != a {
		return "", fmt.Errorf("escrow: %s: entries differ", label)
	}
	return a, nil
}

// TerminalPrompt reads a line from /dev/tty without echo.
func TerminalPrompt(label string) (string, error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("open terminal: %w", err)
	}
	defer tty.Close()
	fmt.Fprintf(tty, "%s: ", label)
	b, err := term.ReadPassword(int(tty.Fd())) //nolint:gosec // fd fits int
	fmt.Fprintln(tty)
	if err != nil {
		return "", fmt.Errorf("read terminal: %w", err)
	}
	return string(b), nil
}

func versionsText(ctx context.Context, c *config.Config) ([]byte, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "created = %s\nproxy image = %s\n", time.Now().UTC().Format(time.RFC3339), c.Proxy.Image)
	for _, name := range []string{"restic", "rclone"} {
		bin := filepath.Join(c.General.BaseDir, "bin", name)
		data, err := os.ReadFile(bin) //nolint:gosec // fixed names under base_dir
		if err != nil {
			return nil, fmt.Errorf("escrow: %w", err)
		}
		out, err := exec.CommandContext(ctx, bin, "version").Output() //nolint:gosec // fixed binary under base_dir
		if err != nil {
			return nil, fmt.Errorf("escrow: %s version: %w", name, err)
		}
		line, _, _ := strings.Cut(string(out), "\n")
		fmt.Fprintf(&buf, "%s = %s (sha256 %x)\n", name, line, sha256.Sum256(data))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		fmt.Fprintf(&buf, "repo %s = rclone:inxt:%s\n", name, c.Repos[name].Remote)
	}
	return buf.Bytes(), nil
}

var keyID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fetchRepo reads the repo's config and keys/* (already restic-encrypted)
// read-only through rclone and saves them to state/escrow/<repo>/.
func fetchRepo(ctx context.Context, baseDir, name, remote string) ([]file, error) {
	root := "inxt:" + remote
	ids, err := rclone(ctx, baseDir, "lsf", "--files-only", root+"/keys")
	if err != nil {
		return nil, fmt.Errorf("escrow: repo %s: list keys: %w", name, err)
	}
	paths := []string{"config"}
	for _, id := range strings.Fields(string(ids)) {
		if !keyID.MatchString(id) { // names become state paths
			return nil, fmt.Errorf("escrow: repo %s: unexpected key file %q", name, id)
		}
		paths = append(paths, "keys/"+id)
	}
	if len(paths) == 1 {
		return nil, fmt.Errorf("escrow: repo %s: no keys under %s/keys", name, root)
	}
	dir := filepath.Join(state.Dir(baseDir), "escrow", name)
	if err := os.RemoveAll(dir); err != nil { // a removed key must not linger in the drill copy
		return nil, fmt.Errorf("escrow: repo %s: %w", name, err)
	}
	var files []file
	for _, p := range paths {
		data, err := rclone(ctx, baseDir, "cat", root+"/"+p)
		if err != nil {
			return nil, fmt.Errorf("escrow: repo %s: cat %s: %w", name, p, err)
		}
		if err := state.WriteFile(filepath.Join(dir, p), data); err != nil {
			return nil, fmt.Errorf("escrow: repo %s: %w", name, err)
		}
		files = append(files, file{"repos/" + name + "/" + p, data})
	}
	return files, nil
}

func rclone(ctx context.Context, baseDir string, args ...string) ([]byte, error) {
	a := append(args, "--retries", "1", "--low-level-retries", "3", "--contimeout", "1m", "--timeout", "5m")
	cmd := exec.CommandContext(ctx, filepath.Join(baseDir, "bin", "rclone"), a...) //nolint:gosec // fixed binary, argv built here
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"RCLONE_CONFIG=" + filepath.Join(state.Dir(baseDir), "rclone.conf"),
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// archive returns the tar of members followed by the manifest.
func archive(members []file) ([]byte, error) {
	var buf, manifest bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	add := func(f file) error {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o600, Size: int64(len(f.data)), ModTime: now, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err := tw.Write(f.data)
		return err
	}
	for _, f := range members {
		if err := add(f); err != nil {
			return nil, fmt.Errorf("escrow: tar %s: %w", f.name, err)
		}
		fmt.Fprintf(&manifest, "%x  %s\n", sha256.Sum256(f.data), f.name)
	}
	if err := add(file{Manifest, manifest.Bytes()}); err != nil {
		return nil, fmt.Errorf("escrow: tar manifest: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("escrow: tar: %w", err)
	}
	return buf.Bytes(), nil
}

// writeEncrypted writes the age encryption of kit to path atomically (0600) and returns its sha256.
func writeEncrypted(path string, kit []byte, recips []age.Recipient) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("escrow: %w", err)
	}
	f, err := os.CreateTemp(dir, ".kit-*.tmp") // created 0600; only ciphertext ever reaches it
	if err != nil {
		return "", fmt.Errorf("escrow: %w", err)
	}
	defer os.Remove(f.Name()) // fails harmlessly after the rename
	h := sha256.New()
	err = func() error {
		w, err := age.Encrypt(io.MultiWriter(f, h), recips...)
		if err != nil {
			return err
		}
		if _, err := w.Write(kit); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		return f.Sync()
	}()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("escrow: encrypt: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return "", fmt.Errorf("escrow: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Test decrypts the kit in r with ids, checks every member against the
// manifest and returns the members. Nothing decrypted is written anywhere.
func Test(r io.Reader, ids ...age.Identity) ([]Member, error) {
	dr, err := age.Decrypt(r, ids...)
	if err != nil {
		return nil, fmt.Errorf("escrow: decrypt: %w", err)
	}
	tr := tar.NewReader(dr)
	var members []Member
	var manifest []byte
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("escrow: read kit: %w", err)
		}
		if hdr.Name == Manifest {
			if manifest, err = io.ReadAll(io.LimitReader(tr, 1<<20)); err != nil {
				return nil, fmt.Errorf("escrow: read manifest: %w", err)
			}
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, tr) //nolint:gosec // uncompressed tar, authenticated by age, hashed not stored
		if err != nil {
			return nil, fmt.Errorf("escrow: read %s: %w", hdr.Name, err)
		}
		members = append(members, Member{Name: hdr.Name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	}
	if manifest == nil {
		return nil, errors.New("escrow: kit has no " + Manifest)
	}
	want := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(manifest))
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok {
			return nil, fmt.Errorf("escrow: bad manifest line %q", sc.Text())
		}
		want[name] = sum
	}
	var errs []error
	for _, m := range members {
		sum, ok := want[m.Name]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("%s: not in manifest", m.Name))
		case sum != m.SHA256:
			errs = append(errs, fmt.Errorf("%s: sha256 mismatch", m.Name))
		}
		delete(want, m.Name)
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		errs = append(errs, fmt.Errorf("%s: in manifest, missing from kit", name))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("escrow: manifest check failed: %w", errors.Join(errs...))
	}
	return members, nil
}

// ParseIdentities reads an identity file: native age keys and plugin
// identities (AGE-PLUGIN-YUBIKEY-1...), one per line, # comments.
func ParseIdentities(r io.Reader) ([]age.Identity, error) {
	var ids []age.Identity
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "AGE-PLUGIN-") {
			id, err := plugin.NewIdentity(line, ui)
			if err != nil {
				return nil, fmt.Errorf("identity line %d: %w", n, err)
			}
			ids = append(ids, id)
			continue
		}
		native, err := age.ParseIdentities(strings.NewReader(line))
		if err != nil {
			return nil, fmt.Errorf("identity line %d: %w", n, err) // age keeps key material out of this error
		}
		ids = append(ids, native...)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read identities: %w", err)
	}
	if len(ids) == 0 {
		return nil, errors.New("no identities found")
	}
	return ids, nil
}

// YubikeyIdentities asks age-plugin-yubikey for the identities of the inserted YubiKeys.
func YubikeyIdentities(ctx context.Context) ([]age.Identity, error) {
	out, err := exec.CommandContext(ctx, "age-plugin-yubikey", "--identity").Output()
	if err != nil {
		return nil, fmt.Errorf("age-plugin-yubikey --identity: %w", err)
	}
	return ParseIdentities(bytes.NewReader(out))
}

// LatestKit returns the newest kit-<date>.tar.age under <base_dir>/escrow.
func LatestKit(baseDir string) (string, error) {
	kits, err := filepath.Glob(filepath.Join(baseDir, "escrow", "kit-*.tar.age"))
	if err != nil || len(kits) == 0 {
		return "", fmt.Errorf("escrow: no kit under %s (run escrow export)", filepath.Join(baseDir, "escrow"))
	}
	return slices.Max(kits), nil // ISO dates sort lexically
}

const runbook = `internxt-offsite disaster recovery (lost NAS). Long version: docs/runbook-dr.md
in the repo. Everything named here is in this kit; versions.txt has the pins and
"repo <name> = rclone:inxt:<remote>" lines. Never run "internxt whoami".

0. NAS possibly stolen: root there controls the Internxt account. Change the
   Internxt password and 2FA in the web app first; put them in internxt.env.
1. Open: age-plugin-yubikey --identity > id.txt; age -d -i id.txt kit.tar.age |
   tar -x -C <tmpfs dir>; sha256sum -c MANIFEST.sha256.
2. Layout (umask 077): <base_dir>/{bin,etc,proxy,secrets,proxy-home,state/proxy,
   cache,tmp}. secrets/restic.pw and secrets/internxt.env from this kit, a new
   random secrets/webdav.pw (no ':'; it only guards the local proxy).
   deploy/compose.yaml -> etc/compose.yaml, deploy/entrypoint.sh -> proxy/entrypoint.sh.
3. Proxy, ONLY with this entrypoint (the stock one runs whoami every 30 s):
   BASE_DIR=<base_dir> INXT_WEBDAV_IMAGE=<proxy image in versions.txt>
   WEBDAV_USERNAME=offsite PROXY_TRASH_MODE=1 \
   docker compose -p internxt-offsite -f <base_dir>/etc/compose.yaml up -d
   Wait for "WebDAV server started" in docker logs inxt-webdav.
   state/proxy/AUTH_FAILED: fix internxt.env (TOTP secret; if 2FA is lost use
   secrets/recovery-codes.txt in the web app), then compose down and up -d.
   401/402 = CLI access revoked: step 9.
4. Client: static restic 0.19.1 and rclone 1.75.2 in bin/ (sha256 in
   versions.txt, same arch). rclone.conf from this kit -> state/rclone.conf,
   then append "pass = " + output of: rclone obscure - < secrets/webdav.pw.
   Env: RCLONE_CONFIG=state/rclone.conf, RESTIC_PASSWORD_FILE=secrets/restic.pw,
   PATH with bin/. Every restic call: -o rclone.connections=2 -o "rclone.args=
   serve restic --stdio --append-only --tpslimit 3 --tpslimit-burst 3".
   Restore only: no backup, forget or prune from this machine.
5. crit first: restic -r rclone:inxt:<crit remote> snapshots --host nas --latest 1
   (Tags = set name), then restore latest --host nas --tag <set> --target <dir>
   --verify. Rerun the same command to resume. Tag seed-partial = set never
   finished its seed.
6. app: from crit take its compose and .env (exact version, Postgres digest)
   and the newest app-db-backup-*.sql.gz, if the crit set holds them. Restore
   the app set from <main remote> into UPLOAD_LOCATION ("latest:<path shown
   by snapshots>"), copy the dump into UPLOAD_LOCATION/backups, check the six
   .app markers, deploy that exact app, load the DB via onboarding
   "Restore from backup", run Thumbnails ALL and Transcode ALL.
7. Remaining sets in priority order (set names = snapshot tags).
8. Bulk alternative: rclone copy inxt:<remote> <disk>/<repo> (resumable), then
   restic -r <disk>/<repo> check --read-data and restore at disk speed.
   Damaged repo config or key: repos/<repo>/config and keys/* here are the
   originals (restic-encrypted); put them into that local copy.
9. CLI revoked: download /<remote> with the Internxt web or desktop app, then
   restic -r <download> check --read-data and restore locally.
10. Secrets: secrets/restic.pw (losing it loses the data), secrets/mnemonic.txt
   (account mnemonic), secrets/recovery-codes.txt (2FA).
`
