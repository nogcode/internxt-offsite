package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/NGarate/internxt-offsite/internal/state"
)

// password reads secrets/webdav.pw like the entrypoint's $(cat): trailing newlines dropped.
func (p *Proxy) password() (string, error) {
	b, err := os.ReadFile(p.path("secrets", "webdav.pw"))
	if err != nil {
		return "", fmt.Errorf("webdav password: %w", err)
	}
	pw := strings.TrimRight(string(b), "\n")
	if pw == "" {
		return "", errors.New("webdav password: secrets/webdav.pw is empty")
	}
	return pw, nil
}

// RcloneConf returns the path WriteRcloneConf writes (RCLONE_CONFIG).
func (p *Proxy) RcloneConf() string { return p.path("state", "rclone.conf") }

// WriteRcloneConf writes state/rclone.conf (0600, atomically) with the [inxt]
// remote. The password reaches rclone obscure on stdin, never on argv.
func (p *Proxy) WriteRcloneConf(ctx context.Context) error {
	pw, err := p.password()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, p.Rclone, "obscure", "-") //nolint:gosec // fixed binary
	cmd.Stdin = strings.NewReader(pw)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("rclone obscure: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	conf := fmt.Sprintf("[inxt]\ntype = webdav\nurl = %s\nvendor = other\nuser = %s\npass = %s\n",
		p.URL, User, strings.TrimSpace(string(out)))
	if err := state.WriteFile(p.RcloneConf(), []byte(conf)); err != nil {
		return fmt.Errorf("rclone.conf: %w", err)
	}
	return nil
}
