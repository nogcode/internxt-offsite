// Package transport runs the pinned rclone against the native internxt remote
// "inxt:" (usage, login probe, conf check) and classifies its auth and transport errors.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// AuthPattern and TransportRE classify rclone 1.76.0 stderr (internxt backend,
// rclone-adapter "<op>: <msg> (status N)"); internal/engine shares them for restic's
// "rclone: "-prefixed lines. Status codes anchor on "status NNN", never on bare numbers.
const AuthPattern = `\bstatus 40[12]\b|rclone config reconnect|2FA code required`

var (
	TransportRE = regexp.MustCompile(`(?i)connection refused|connection reset|broken pipe|i/o timeout|timeout awaiting|handshake timeout|Client\.Timeout|deadline exceeded|no such host|server misbehaving|dial tcp|unreachable|unexpected HTTP response \(5\d\d\)|\bstatus (?:408|429|5\d\d)\b|too many requests|rclone stdio connection already closed|use of closed network connection|server closed idle connection|http2: server sent GOAWAY|\bEOF\b|connection timed out`)
	authRE      = regexp.MustCompile(AuthPattern)
)

// AuthHint is the one message for a failure whose stderr matched AuthPattern;
// the first AuthPattern match in matched decides. It names rclone and env's RCLONE_CONFIG in full:
// rclone is not on PATH on the NAS.
func AuthHint(matched, rclone string, env []string) string {
	if authRE.FindString(matched) == "status 402" {
		return "Internxt refused rclone access (status 402): the plan or account has no rclone access, and a reconnect does not help"
	}
	var conf string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "RCLONE_CONFIG="); ok {
			conf = v // the last one wins, as in exec
		}
	}
	return fmt.Sprintf(`Internxt login failed: run "%s config reconnect inxt:" with RCLONE_CONFIG=%s`, rclone, conf)
}

// Remote runs the pinned rclone against the native internxt remote "inxt:".
// NewRemote fills every field; tests may override them.
type Remote struct {
	Rclone  string        // rclone binary
	Conf    string        // RCLONE_CONFIG; rclone rewrites its token in it
	Env     []string      // the complete child environment
	Timeout time.Duration // per rclone call
	Type    string        // the [inxt] type CheckConf wants
}

func NewRemote(c *config.Config) *Remote {
	b := c.General.BaseDir
	conf := filepath.Join(b, "secrets", "rclone.conf")
	return &Remote{
		Rclone:  filepath.Join(b, "bin", "rclone"),
		Conf:    conf,
		Env:     []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "RCLONE_CONFIG=" + conf},
		Timeout: 2 * time.Minute,
		Type:    "internxt",
	}
}

// rclone runs one rclone command on a deadline and returns its stdout. A failure
// is exitcode.Auth or exitcode.Transport when stderr (or the deadline) says so.
func (r *Remote) rclone(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	// about and lsjson never retry whole operations, so --retries would be a no-op
	args = append(args, "--contimeout", "30s", "--timeout", "1m", "--low-level-retries", "3")
	cmd := exec.CommandContext(ctx, r.Rclone, args...) //nolint:gosec // fixed binary, args built here
	cmd.Env = r.Env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.Output()
	if err == nil {
		return out, nil
	}
	if ctx.Err() != nil {
		err = ctx.Err() // "context deadline exceeded" says more than "signal: killed"
	}
	msg := strings.TrimSpace(stderr.String())
	if len(msg) > 4<<10 {
		msg = msg[len(msg)-4<<10:]
	}
	if m := authRE.FindString(msg); m != "" {
		return nil, &exitcode.Error{Code: exitcode.Auth, Err: fmt.Errorf("rclone %s: %s: %w\n%s", args[0], AuthHint(m, r.Rclone, r.Env), err, msg)}
	}
	err = fmt.Errorf("rclone %s: %w\n%s", args[0], err, msg)
	if errors.Is(err, context.DeadlineExceeded) || TransportRE.MatchString(msg) {
		return nil, &exitcode.Error{Code: exitcode.Transport, Err: err}
	}
	return nil, err
}

// Usage is the account usage in bytes, from "rclone about --json inxt:".
type Usage struct {
	Used  int64
	Limit int64
}

// Usage reads "rclone about --json inxt:": Used is "used", Limit is "total" (bytes).
func (r *Remote) Usage(ctx context.Context) (Usage, error) {
	out, err := r.rclone(ctx, "about", "--json", "inxt:")
	if err != nil {
		return Usage{}, err
	}
	var a struct {
		Total *int64 `json:"total"`
		Used  *int64 `json:"used"`
	}
	if err := json.Unmarshal(out, &a); err != nil {
		return Usage{}, fmt.Errorf("rclone about: %w", err)
	}
	if a.Total == nil || a.Used == nil {
		return Usage{}, errors.New("rclone about: no total or used in its output")
	}
	if *a.Total <= 0 {
		return Usage{}, fmt.Errorf("rclone about: plan limit is %d bytes", *a.Total)
	}
	return Usage{Used: *a.Used, Limit: *a.Total}, nil
}

// Size prints bytes for people, in the largest unit that fits.
func Size(n int64) string {
	const units = "KMGT"
	f, u := float64(n), -1
	for f >= 1024 && u < len(units)-1 {
		f, u = f/1024, u+1
	}
	switch {
	case u < 0:
		return fmt.Sprintf("%d bytes", n)
	case units[u] == 'T': // one decimal of these is 100 GiB
		return fmt.Sprintf("%.2f TiB", f)
	}
	return fmt.Sprintf("%.1f %ciB", f, units[u])
}

// Ping lists the remote root: it fails when the login or the network does.
func (r *Remote) Ping(ctx context.Context) error {
	_, err := r.rclone(ctx, "lsjson", "--max-depth", "1", "inxt:")
	return err
}

// CheckConf checks that the conf is a regular 0600 file whose [inxt] has
// type = r.Type. Errors never quote the file: it holds the account secrets.
func (r *Remote) CheckConf() error {
	fi, err := os.Lstat(r.Conf)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		return fmt.Errorf("%s must be a regular file with mode 0600 (rclone rewrites its token in it), is %s", r.Conf, fi.Mode())
	}
	b, err := os.ReadFile(r.Conf)
	if err != nil {
		return err
	}
	var section string
	for l := range strings.Lines(string(b)) {
		l = strings.TrimSpace(l)
		switch {
		case l == "" || l[0] == '#' || l[0] == ';':
		case l[0] == '[' && strings.HasSuffix(l, "]"):
			section = strings.TrimSpace(l[1 : len(l)-1])
		case section == "inxt":
			if k, v, ok := strings.Cut(l, "="); ok && strings.TrimSpace(k) == "type" {
				if strings.TrimSpace(v) != r.Type {
					return fmt.Errorf("[inxt] in %s is not type = %s", r.Conf, r.Type)
				}
				return nil
			}
		}
	}
	return fmt.Errorf("%s has no [inxt] remote with a type", r.Conf)
}
