package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

// covers the entrypoint's one login and its 180 s healthcheck start period
const proxyReadyTimeout = 5 * time.Minute

// proxyURLEnv overrides the proxy's WebDAV root; the integration tests point it at a stand-in.
const proxyURLEnv = "INTERNXT_OFFSITE_PROXY_URL"

func newProxy(c *config.Config) (*transport.Proxy, error) {
	p := transport.New(c)
	if u := os.Getenv(proxyURLEnv); u != "" {
		if !loopbackURL(u) {
			return nil, &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf("%s must be http://127.0.0.1:<port>/, got %q", proxyURLEnv, u)}
		}
		p.URL = u
	}
	return p, nil
}

// loopbackURL reports whether s is exactly http://127.0.0.1:<port>/: the WebDAV
// password is sent there, so no userinfo, other host, path or query.
func loopbackURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port < 65536 && s == "http://127.0.0.1:"+u.Port()+"/"
}

// startProxy writes rclone.conf, starts the proxy and checks its WebDAV
// config: everything restic needs before it can reach a repo.
func startProxy(ctx context.Context, p *transport.Proxy) error {
	if err := p.WriteRcloneConf(ctx); err != nil {
		return err
	}
	if err := p.Up(ctx); err != nil {
		return err
	}
	if err := p.WaitReady(ctx, proxyReadyTimeout); err != nil {
		return err
	}
	return p.CheckConfig()
}

func cmdProxy(c *config.Config, args []string) error {
	if len(args) != 1 || !slices.Contains([]string{"up", "down", "status"}, args[0]) {
		return usageError("usage: proxy up|down|status")
	}
	ctx := context.Background()
	p, err := newProxy(c)
	if err != nil {
		return err
	}
	switch args[0] {
	case "up":
		// a manual "proxy up" after AUTH_FAILED means "credentials fixed, try one login again"
		if _, failed := p.AuthFailed(); failed {
			if err := p.Down(ctx); err != nil {
				return err
			}
		}
		return startProxy(ctx, p)
	case "down":
		return p.Down(ctx)
	}
	st, err := p.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "%s: %s\n", transport.Container, describe(st))
	if msg, failed := p.AuthFailed(); failed {
		return &exitcode.Error{Code: exitcode.Auth, Err: errors.New(msg)}
	}
	if !st.Running() {
		return &exitcode.Error{Code: exitcode.Transport, Err: errors.New("proxy is not running")}
	}
	return nil
}

func describe(st transport.Status) string {
	state := st.State
	if state == "" {
		state = "not created"
	}
	if st.Health != "" {
		state += " (" + st.Health + ")"
	}
	return state
}
