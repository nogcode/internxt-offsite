// Package transport runs the Internxt WebDAV proxy container and the plumbing
// restic needs to reach it: readiness, the generated rclone.conf and CLI probes.
package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const (
	Project   = "internxt-offsite" // docker compose project
	Container = "inxt-webdav"      // container_name and service in compose.yaml
	User      = "offsite"          // WebDAV basic-auth user, not secret
	URL       = "http://127.0.0.1:3005/"
)

// Proxy drives the proxy of one base_dir. New fills every field.
type Proxy struct {
	BaseDir   string
	Image     string
	TrashMode bool
	Docker    string // docker binary
	Rclone    string // rclone binary, for obscure
	URL       string // WebDAV root
}

func New(c *config.Config) *Proxy {
	return &Proxy{
		BaseDir:   c.General.BaseDir,
		Image:     c.Proxy.Image,
		TrashMode: c.Proxy.TrashMode,
		Docker:    "docker",
		Rclone:    filepath.Join(c.General.BaseDir, "bin", "rclone"),
		URL:       URL,
	}
}

func (p *Proxy) path(elem ...string) string {
	return filepath.Join(append([]string{p.BaseDir}, elem...)...)
}

func transportErr(err error) error { return &exitcode.Error{Code: exitcode.Transport, Err: err} }

func (p *Proxy) compose(ctx context.Context, args ...string) ([]byte, error) {
	trash := "0"
	if p.TrashMode {
		trash = "1"
	}
	// installed from the repo's deploy/ as etc/compose.yaml and proxy/entrypoint.sh (ADR-002 layout)
	a := append([]string{"compose", "-p", Project, "-f", p.path("etc", "compose.yaml")}, args...)
	cmd := exec.CommandContext(ctx, p.Docker, a...) //nolint:gosec // fixed binary, argv built here
	cmd.Env = append(os.Environ(), "BASE_DIR="+p.BaseDir, "INXT_WEBDAV_IMAGE="+p.Image,
		"WEBDAV_USERNAME="+User, "PROXY_TRASH_MODE="+trash)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, transportErr(fmt.Errorf("docker compose %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String())))
	}
	return out, nil
}

// Up starts the proxy (no-op when it runs). A container that is running with
// AUTH_FAILED is left alone: restarting it on every tick would loop logins.
func (p *Proxy) Up(ctx context.Context) error {
	// a missing bind source would make docker create a directory in its place
	for _, f := range []string{"internxt.env", "webdav.pw"} {
		if fi, err := os.Stat(p.path("secrets", f)); err != nil || !fi.Mode().IsRegular() {
			return fmt.Errorf("proxy up: secrets/%s must be a regular file", f)
		}
	}
	for _, d := range []string{"proxy-home", "state/proxy"} {
		if err := os.MkdirAll(p.path(d), 0o700); err != nil {
			return fmt.Errorf("proxy up: %w", err)
		}
	}
	st, err := p.Status(ctx)
	if err != nil {
		return err
	}
	if !st.Running() {
		// stale marker from the last run; WaitReady would report it before the entrypoint removes it
		if err := os.Remove(p.path("state", "proxy", "AUTH_FAILED")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("proxy up: %w", err)
		}
	}
	_, err = p.compose(ctx, "up", "-d")
	return err
}

// Down stops and removes the proxy container; its data lives in bind mounts.
func (p *Proxy) Down(ctx context.Context) error {
	_, err := p.compose(ctx, "down")
	return err
}

// Status is the proxy container state as docker compose reports it.
type Status struct {
	State  string // running, exited, ...; empty when no container exists
	Health string // healthy, unhealthy, starting; empty without a healthcheck result
}

func (s Status) Running() bool { return s.State == "running" }

func (p *Proxy) Status(ctx context.Context) (Status, error) {
	out, err := p.compose(ctx, "ps", "--all", "--format", "json")
	if err != nil {
		return Status{}, err
	}
	return parsePS(out)
}

// parsePS reads compose v2.21+ output: one JSON object per line.
func parsePS(out []byte) (Status, error) {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var c struct{ Service, State, Health string }
		if err := json.Unmarshal(line, &c); err != nil {
			return Status{}, fmt.Errorf("docker compose ps: %w (needs docker compose v2.21+)", err)
		}
		if c.Service == Container {
			return Status{State: c.State, Health: c.Health}, nil
		}
	}
	return Status{}, sc.Err()
}

// AuthFailed returns the entrypoint's AUTH_FAILED marker line, if present.
func (p *Proxy) AuthFailed() (string, bool) {
	b, err := os.ReadFile(p.path("state", "proxy", "AUTH_FAILED"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", false
	case err != nil: // the container writes it root 0600: unreadable still means failed
		return "AUTH_FAILED (marker unreadable: " + err.Error() + ")", true
	}
	return strings.TrimSpace(string(b)), true
}

var pollEvery = 2 * time.Second

// WaitReady polls an authenticated PROPFIND (Depth 0) on the WebDAV root until it
// returns 207. A 401, or AUTH_FAILED while WebDAV does not answer 207, ends it at
// once (exitcode.Auth); anything else is retried until timeout (exitcode.Transport).
// A 207 wins over the marker: the entrypoint also writes it after a network outage
// and keeps it until its next probe, up to 30 min later.
func (p *Proxy) WaitReady(ctx context.Context, timeout time.Duration) error {
	pw, err := p.password()
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	deadline := time.Now().Add(timeout)
	for {
		code, last := propfind(ctx, client, p.URL, pw)
		switch code {
		case http.StatusMultiStatus:
			return nil
		case http.StatusUnauthorized:
			return &exitcode.Error{Code: exitcode.Auth, Err: errors.New("proxy: WebDAV basic auth rejected (secrets/webdav.pw changed? run proxy down and proxy up)")}
		}
		if msg, ok := p.AuthFailed(); ok {
			return &exitcode.Error{Code: exitcode.Auth, Err: fmt.Errorf("proxy: %s (fix secrets/internxt.env or the account, then run proxy up)", msg)}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		left := time.Until(deadline)
		if left <= 0 {
			return transportErr(fmt.Errorf("proxy not ready after %s: %s", timeout, last))
		}
		t := time.NewTimer(min(pollEvery, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// propfind returns the status code, or 0 and the error text.
func propfind(ctx context.Context, client *http.Client, url, pw string) (int, string) {
	req, err := http.NewRequestWithContext(ctx, "PROPFIND", url, nil)
	if err != nil {
		return 0, err.Error()
	}
	req.Header.Set("Depth", "0")
	req.SetBasicAuth(User, pw)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	_ = resp.Body.Close()
	return resp.StatusCode, "last PROPFIND status " + resp.Status
}

// CheckConfig checks the WebDAV config the entrypoint wrote into proxy-home.
func (p *Proxy) CheckConfig() error {
	b, err := os.ReadFile(p.path("proxy-home", "config.webdav.inxt"))
	if err != nil {
		return fmt.Errorf("proxy config: %w", err)
	}
	var c struct { // no password field: it is never decoded
		Host                   string `json:"host"`
		CustomAuth             bool   `json:"customAuth"`
		DeleteFilesPermanently *bool  `json:"deleteFilesPermanently"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return fmt.Errorf("proxy config: config.webdav.inxt: %w", err)
	}
	switch {
	case c.Host != "0.0.0.0":
		return fmt.Errorf("proxy config: host is %q, want 0.0.0.0", c.Host)
	case !c.CustomAuth:
		return errors.New("proxy config: customAuth is off")
	case p.TrashMode && (c.DeleteFilesPermanently == nil || *c.DeleteFilesPermanently):
		return errors.New("proxy config: deleteFilesPermanently is not false although trash_mode is on")
	}
	return nil
}
