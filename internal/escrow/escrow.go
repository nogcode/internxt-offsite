// Package escrow builds the age-encrypted key escrow kit and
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

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

// Manifest is the last kit member: "<sha256>  <name>" lines (sha256sum format) for every other member.
const Manifest = "MANIFEST.sha256"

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

// Export builds the kit for c, encrypts it to every recovery_kit.public_keys and
// writes it to out (DefaultPath when empty) with mode 0600. Then it saves each
// repo's remote config and keys/* to state/escrow/<repo>/ for the drill.
// From secrets/ only restic.pw enters the kit: rclone.conf (full account access)
// stays out, and a new machine logs in afresh. It returns the written path
// and its sha256.
func Export(ctx context.Context, c *config.Config, out string) (path, sum string, err error) {
	recips, err := recipients(c.Escrow.Recipients)
	if err != nil {
		return "", "", err
	}
	b := c.General.BaseDir
	pw, err := os.ReadFile(filepath.Join(b, "secrets", "restic.pw")) //nolint:gosec // fixed name under base_dir
	if err != nil {
		return "", "", fmt.Errorf("recovery kit: %w", err)
	}
	members := []file{{"secrets/restic.pw", pw}}
	settings, err := settingsFiles(c)
	if err != nil {
		return "", "", err
	}
	members = append(members, settings...)
	// rclone reads the repo keys through it; stat only, its content never enters the kit
	if _, err := os.Stat(filepath.Join(b, "secrets", "rclone.conf")); err != nil {
		return "", "", fmt.Errorf("recovery kit: %w", err)
	}

	versions, err := versionsText(ctx, c)
	if err != nil {
		return "", "", err
	}
	rb := runbook
	if c.Disk != nil {
		rb += "\nThe rotated disk (RESTORE.txt on it says the same):\n\n" + disk.RestoreText
	}
	members = append(members, file{"versions.txt", versions}, file{"RUNBOOK.txt", []byte(rb)})

	names := slices.Sorted(maps.Keys(c.Repos))
	fetched := map[string][]file{}
	for _, name := range names {
		files, err := fetchRepo(ctx, c, name)
		if err != nil {
			return "", "", err
		}
		fetched[name] = files
		members = append(members, files...)
	}

	kit, err := archive(members)
	if err != nil {
		return "", "", err
	}
	if out == "" {
		out = DefaultPath(b, time.Now())
	}
	if sum, err = writeEncrypted(out, kit, recips); err != nil {
		return "", "", err
	}
	// only now: the drill copy must never match a kit that was not written
	for _, name := range names {
		if err := saveDrillCopy(b, name, fetched[name]); err != nil {
			return out, sum, fmt.Errorf("recovery kit: %s written, but not the copy that restore-test compares with (run recovery-kit create again): %w", out, err)
		}
	}
	return out, sum, nil
}

type file struct {
	name string
	data []byte
}

// settingsFiles returns etc/config.toml and the hooks and exclude files its sets
// name: a fixed list, not all of etc/, so a stray secret there never enters the kit.
func settingsFiles(c *config.Config) ([]file, error) {
	names := []string{"etc/config.toml"}
	for _, s := range c.Sets {
		for _, f := range []string{s.PreHook, s.PostHook, s.ExcludeFile} {
			if f = filepath.Clean(f); f != "." && !slices.Contains(names, f) { // "" cleans to "."
				names = append(names, f)
			}
		}
	}
	files := make([]file, len(names))
	for i, n := range names {
		data, err := os.ReadFile(filepath.Join(c.General.BaseDir, n)) //nolint:gosec // root-owned config names them, relative to base_dir
		if err != nil {
			return nil, fmt.Errorf("recovery kit: %w", err)
		}
		files[i] = file{n, data}
	}
	return files, nil
}

// recipients parses native age recipients and plugin ones (age1yubikey1...),
// and checks each plugin binary is on PATH before anything is fetched.
func recipients(ss []string) ([]age.Recipient, error) {
	if len(ss) == 0 {
		return nil, errors.New("recovery kit: recovery_kit.public_keys is empty")
	}
	var rs []age.Recipient
	for i, s := range ss {
		//nolint:staticcheck // not ParsePostQuantumRecipients: it rejects the X25519 keys existing configs use; hybrid ones parse here too
		if native, err := age.ParseRecipients(strings.NewReader(s)); err == nil {
			rs = append(rs, native...)
			continue
		}
		r, err := plugin.NewRecipient(s, ui)
		if err != nil {
			return nil, fmt.Errorf("recovery_kit.public_keys[%d]: %w", i, err)
		}
		if _, err := exec.LookPath("age-plugin-" + r.Name()); err != nil {
			return nil, fmt.Errorf("recovery_kit.public_keys[%d]: %w", i, err)
		}
		rs = append(rs, r)
	}
	return rs, nil
}

func versionsText(ctx context.Context, c *config.Config) ([]byte, error) {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "created = %s\n", time.Now().UTC().Format(time.RFC3339))
	for _, name := range []string{"restic", "rclone"} {
		bin := filepath.Join(c.General.BaseDir, "bin", name)
		data, err := os.ReadFile(bin) //nolint:gosec // fixed names under base_dir
		if err != nil {
			return nil, fmt.Errorf("recovery kit: %w", err)
		}
		line, err := engine.Version(ctx, bin)
		if err != nil {
			return nil, fmt.Errorf("recovery kit: %w", err)
		}
		fmt.Fprintf(&buf, "%s = %s (sha256 %x)\n", name, line, sha256.Sum256(data))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		fmt.Fprintf(&buf, "repo %s = rclone:inxt:%s\n", name, c.Repos[name].Remote)
	}
	return buf.Bytes(), nil
}

var keyID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// fetchRepo reads the repo's config and keys/* (already restic-encrypted)
// read-only through verify's rclone (its limits and login hint), as kit members repos/<repo>/<path>.
func fetchRepo(ctx context.Context, c *config.Config, name string) ([]file, error) {
	r, err := verify.New(c, name)
	if err != nil {
		return nil, fmt.Errorf("recovery kit: %w", err)
	}
	root := r.Remote
	var ids bytes.Buffer
	if err := r.Rclone(ctx, nil, &ids, "lsf", "--files-only", root+"/keys"); err != nil {
		return nil, fmt.Errorf("recovery kit: repo %s: list keys: %w", name, err)
	}
	paths := []string{"config"}
	for _, id := range strings.Fields(ids.String()) {
		if !keyID.MatchString(id) { // names become state paths
			return nil, fmt.Errorf("recovery kit: repo %s: unexpected key file %q", name, id)
		}
		paths = append(paths, "keys/"+id)
	}
	if len(paths) == 1 {
		return nil, fmt.Errorf("recovery kit: repo %s: no keys under %s/keys", name, root)
	}
	var files []file
	for _, p := range paths {
		var data bytes.Buffer
		if err := r.Rclone(ctx, nil, &data, "cat", root+"/"+p); err != nil {
			return nil, fmt.Errorf("recovery kit: repo %s: cat %s: %w", name, p, err)
		}
		files = append(files, file{"repos/" + name + "/" + p, data.Bytes()})
	}
	return files, nil
}

// saveDrillCopy replaces state/escrow/<repo>/ with the repo's kit members.
// Cut short, it leaves the copy incomplete, which the drill reports.
func saveDrillCopy(baseDir, name string, files []file) error {
	dir := filepath.Join(state.Dir(baseDir), "escrow", name)
	if err := os.RemoveAll(dir); err != nil { // a removed key must not linger in the drill copy
		return fmt.Errorf("repo %s: %w", name, err)
	}
	for _, f := range files {
		if err := state.WriteFile(filepath.Join(dir, strings.TrimPrefix(f.name, "repos/"+name+"/")), f.data); err != nil {
			return fmt.Errorf("repo %s: %w", name, err)
		}
	}
	return nil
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
			return nil, fmt.Errorf("recovery kit: tar %s: %w", f.name, err)
		}
		fmt.Fprintf(&manifest, "%x  %s\n", sha256.Sum256(f.data), f.name)
	}
	if err := add(file{Manifest, manifest.Bytes()}); err != nil {
		return nil, fmt.Errorf("recovery kit: tar manifest: %w", err)
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("recovery kit: tar: %w", err)
	}
	return buf.Bytes(), nil
}

// writeEncrypted writes the age encryption of kit to path atomically (0600) and returns its sha256.
func writeEncrypted(path string, kit []byte, recips []age.Recipient) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("recovery kit: %w", err)
	}
	f, err := os.CreateTemp(dir, ".kit-*.tmp") // created 0600; only ciphertext ever reaches it
	if err != nil {
		return "", fmt.Errorf("recovery kit: %w", err)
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
		return "", fmt.Errorf("recovery kit: encrypt: %w", err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return "", fmt.Errorf("recovery kit: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Test decrypts the kit in r with ids, checks every member against the
// manifest and returns the members. Nothing decrypted is written anywhere.
func Test(r io.Reader, ids ...age.Identity) ([]Member, error) {
	dr, err := age.Decrypt(r, ids...)
	if err != nil {
		return nil, fmt.Errorf("recovery kit: decrypt: %w", err)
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
			return nil, fmt.Errorf("recovery kit: read kit: %w", err)
		}
		if hdr.Name == Manifest {
			if manifest, err = io.ReadAll(io.LimitReader(tr, 1<<20)); err != nil {
				return nil, fmt.Errorf("recovery kit: read manifest: %w", err)
			}
			continue
		}
		h := sha256.New()
		n, err := io.Copy(h, tr) //nolint:gosec // uncompressed tar, authenticated by age, hashed not stored
		if err != nil {
			return nil, fmt.Errorf("recovery kit: read %s: %w", hdr.Name, err)
		}
		members = append(members, Member{Name: hdr.Name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	}
	if manifest == nil {
		return nil, errors.New("recovery kit: kit has no " + Manifest)
	}
	want := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(manifest))
	for sc.Scan() {
		sum, name, ok := strings.Cut(sc.Text(), "  ")
		if !ok {
			return nil, fmt.Errorf("recovery kit: bad manifest line %q", sc.Text())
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
		return nil, fmt.Errorf("recovery kit: manifest check failed: %w", errors.Join(errs...))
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
		return "", fmt.Errorf("recovery kit: none under %s (run recovery-kit create)", filepath.Join(baseDir, "escrow"))
	}
	return slices.Max(kits), nil // ISO dates sort lexically
}

const runbook = `internxt-offsite disaster recovery (lost NAS). Long version: docs/dr-runbook.md
in the repo. This kit holds secrets/restic.pw, each repo's config and keys/*,
versions.txt (pins and "repo <name> = rclone:inxt:<remote>" lines), and
etc/config.toml with the hooks and exclude files it names. The
Internxt email, password and 2FA or recovery codes are NOT in it: the owner
keeps them apart.

0. NAS possibly stolen: its secrets/rclone.conf gives full access to the
   Internxt account. Change the Internxt password and 2FA in the web app first.
1. Open: age-plugin-yubikey --identity > id.txt; age -d -i id.txt kit.tar.age |
   tar -x -C <tmpfs dir>; (cd <tmpfs dir> && sha256sum -c MANIFEST.sha256).
   Have the Internxt email, password and 2FA (or recovery codes) at hand.
2. Any Linux: static restic 0.20.0 and rclone 1.76.1, both first on PATH
   (restic runs "rclone" from there). Check each release archive against its
   publisher's SHA256SUMS; versions.txt has the sha256 of the binaries
   installed on the NAS (its architecture only).
3. As root, umask 077: export RCLONE_CONFIG=<dir>/rclone.conf (a NEW empty
   file) RESTIC_PASSWORD_FILE=<kit dir>/secrets/restic.pw. New login:
   rclone config -> n -> name inxt -> storage internxt (email, password, 2FA).
   A="serve restic --stdio --append-only --timeout 15m --contimeout 1m"
   A="$A --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"
   Every restic call: --retry-lock 3h -o rclone.connections=4
   -o "rclone.args=$A". Restore only: no backup, forget or prune from this
   machine. "repo already locked, waiting": the NAS holds an exclusive lock;
   let it wait, rerun if it exits 11 after 3 h. NAS gone, or off for more
   than 30 minutes: run restic unlock once (it removes only locks older than
   30 minutes). Do not unlock while the NAS may be running; never
   unlock --remove-all.
4. restic -r rclone:inxt:<remote> snapshots --host nas. Tags = set name; add
   --tag <set> to filter. Tag seed-partial = set never finished its initial backup.
5. Restore by snapshot subpath (the Paths column of step 4; restic ls <id>
   shows what is below it), as root so the numeric uid/gid the containers
   expect survive:
   restic -r rclone:inxt:<remote> restore <id>:<vol>/.offsite-snap/<set>/<n>/<dir>
   --target <new dir for that project> --exclude-xattr 'security.*' --verify
   Rerun the same command to resume. clouds: chown to the new user if needed.
6. Start each services project and check it; services first, clouds after.
7. Damaged repo config or key: repos/<repo>/config and keys/* here are the
   originals (restic-encrypted). rclone copy inxt:<remote> <disk>/<repo>, put
   them into that copy, then restic -r <disk>/<repo> check --read-data and
   restore from it.
8. Secrets: secrets/restic.pw (losing it loses the data).
9. New NAS: put etc/config.toml and the hooks back under base_dir, owned by
   root, hooks chmod 755. Check paths, container names and base_dir in them.
`
