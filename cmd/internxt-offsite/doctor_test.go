package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

func TestParseVersion(t *testing.T) {
	for out, want := range map[string]string{
		"restic 0.19.1 compiled with go1.26.4 on linux/amd64\n": "0.19.1",
		"rclone v1.76.0\n- os/version: x\n":                     "1.76.0",
		"":                                                      "",
		"garbage":                                               "",
	} {
		if got := parseVersion(out); got != want {
			t.Errorf("parseVersion(%q) = %q, want %q", out, got, want)
		}
	}
}

func TestBinVersion(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write("good", "#!/bin/sh\necho 'restic 0.19.1 compiled with go'\n", 0o700)
	old := write("old", "#!/bin/sh\necho 'restic 0.18.0 compiled with go'\n", 0o700)
	noexec := write("noexec", "", 0o600)
	ctx := context.Background()
	if v, err := binVersion(ctx, good, "0.19.1"); err != nil || v != "0.19.1" {
		t.Errorf("good: %q %v", v, err)
	}
	for _, p := range []string{old, noexec, filepath.Join(dir, "missing")} {
		if _, err := binVersion(ctx, p, "0.19.1"); err == nil {
			t.Errorf("%s: no error", p)
		}
	}
}

func TestCheckSecrets(t *testing.T) {
	req := []string{"restic.pw", "webdav.pw"}
	tests := []struct {
		name     string
		dirMode  os.FileMode
		files    map[string]os.FileMode
		euid     int
		wantErr  string
		wantWarn bool
	}{
		{"ok as non-root warns", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "webdav.pw": 0o400}, 1000, "", true},
		{"root enforces owner", 0o700, map[string]os.FileMode{"restic.pw": 0o600, "webdav.pw": 0o600}, 0, "want root", false},
		{"loose dir", 0o750, map[string]os.FileMode{"restic.pw": 0o600, "webdav.pw": 0o600}, 1000, "mode 0700", false},
		{"loose file", 0o700, map[string]os.FileMode{"restic.pw": 0o644, "webdav.pw": 0o600}, 1000, "restic.pw must be a regular file with mode 0600", true},
		{"missing", 0o700, map[string]os.FileMode{"restic.pw": 0o600}, 1000, "missing webdav.pw", true},
	}
	for _, tt := range tests {
		if tt.euid == 0 && os.Geteuid() == 0 {
			continue // files would be root-owned; the case needs a non-root owner
		}
		dir := filepath.Join(t.TempDir(), "secrets")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for f, m := range tt.files {
			p := filepath.Join(dir, f)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(p, m); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(dir, tt.dirMode); err != nil {
			t.Fatal(err)
		}
		warn, err := checkSecrets(dir, req, tt.euid)
		if (tt.wantErr == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.wantErr)) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.wantErr)
		}
		if (warn != "") != tt.wantWarn {
			t.Errorf("%s: warn = %q", tt.name, warn)
		}
		if err != nil && strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: error spans lines: %q", tt.name, err)
		}
	}
}

func TestRequiredSecrets(t *testing.T) {
	c := &config.Config{Notify: config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}}
	if got := strings.Join(requiredSecrets(c), ","); got != "internxt.env,restic.pw,webdav.pw,hc.url" {
		t.Errorf("requiredSecrets = %s", got)
	}
}

func TestChecksReport(t *testing.T) {
	var b bytes.Buffer
	k := &checks{w: &b}
	k.report("a", "fine", nil)
	k.report("b", "", &exitcode.Error{Code: exitcode.Transport, Err: errors.New("down\nstderr tail")})
	k.report("c", "", errors.New("plain"))
	k.note("WARN", "d", "dev")
	want := "OK    a: fine\nFAIL  b: down\nFAIL  c: plain\nWARN  d: dev\n"
	if b.String() != want || k.worst != exitcode.Transport {
		t.Errorf("got %q worst %d", b.String(), k.worst)
	}
}

func TestAborts(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(live)
	cancel()
	tests := []struct {
		ctx  context.Context
		err  error
		want bool
	}{
		{live, errors.New("hook failed"), false},
		{live, &exitcode.Error{Code: exitcode.Partial, Err: errors.New("x")}, false},
		{live, &exitcode.Error{Code: exitcode.Locked, Err: errors.New("x")}, false},
		{live, errors.Join(errors.New("post"), &exitcode.Error{Code: exitcode.Transport, Err: errors.New("x")}), true},
		{live, &exitcode.Error{Code: exitcode.Auth, Err: errors.New("x")}, true},
		{live, fmt.Errorf("restic backup: %w", engine.ErrInterrupted), true},
		{done, errors.New("hook killed"), true},
	}
	for i, tt := range tests {
		if got := aborts(tt.ctx, tt.err); got != tt.want {
			t.Errorf("%d: aborts(%v) = %v", i, tt.err, got)
		}
	}
}

func TestNewProxyURL(t *testing.T) {
	c := config.Default()
	c.General.BaseDir = "/base"
	for u, ok := range map[string]bool{
		"":                                 true,
		"http://127.0.0.1:41234/":          true,
		"http://example.com:80/":           false,
		"http://127.0.0.1:3005":            false,
		"http://127.0.0.1:80@example.com/": false,
		"http://u:p@127.0.0.1:3005/":       false,
		"http://127.0.0.1:3005/x/":         false,
		"http://127.0.0.1:3005/?a=b":       false,
		"http://127.0.0.1:3005/#f":         false,
		"https://127.0.0.1:3005/":          false,
		"http://127.0.0.1:0/":              false,
		"http://127.0.0.1:99999/":          false,
		"http://127.0.0.1:/":               false,
		"http://127.0.0.1.example.com:1/":  false,
	} {
		t.Setenv(proxyURLEnv, u)
		p, err := newProxy(c)
		if (err == nil) != ok {
			t.Errorf("%q: %v", u, err)
		}
		if err == nil && u != "" && p.URL != u {
			t.Errorf("%q: URL = %q", u, p.URL)
		}
	}
}

func TestAccountChecks(t *testing.T) {
	docker, err := filepath.Abs("../../internal/transport/testdata/docker")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER_LOG", filepath.Join(t.TempDir(), "docker.log"))
	p := &transport.Proxy{Docker: docker}
	tests := []struct {
		name, out, rc string
		worst         int
		want          []string
	}{
		{"ok", `{"success":true,"config":{"Used space":"512.00 GB","Available space":"1.00 TB"},"list":{}}`, "0", exitcode.OK,
			[]string{"OK    entitlement:", "OK    quota: 512.0 GiB used of 1024.0 GiB (50%)"}},
		{"revoked", `{"success":false,"message":"Payment required"}`, "1", exitcode.Auth,
			[]string{"FAIL  entitlement: internxt list failed: Payment required", "FAIL  quota:"}},
		{"docker exec fails", "", "1", exitcode.Transport, []string{"FAIL  entitlement: internxt list:"}},
		{"usage not fetched", `{"success":true,"config":{"Used space":"-","Available space":"1.00 TB"},"list":{}}`, "0", exitcode.Fail,
			[]string{"OK    entitlement:", `FAIL  quota: internxt config: used space: unparsable size "-"`}},
		{"zero limit", `{"success":true,"config":{"Used space":"0 B","Available space":"0 B"},"list":{}}`, "0", exitcode.Fail,
			[]string{"FAIL  quota: internxt config: plan limit is 0 bytes"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FAKE_DOCKER_OUT", tt.out)
			t.Setenv("FAKE_DOCKER_RC", tt.rc)
			var b bytes.Buffer
			k := &checks{w: &b}
			accountChecks(context.Background(), k, p)
			for _, w := range tt.want {
				if !strings.Contains(b.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, b.String())
				}
			}
			if k.worst != tt.worst {
				t.Errorf("worst = %d, want %d", k.worst, tt.worst)
			}
		})
	}
}

func TestWorse(t *testing.T) {
	tests := []struct{ a, b, want int }{
		{exitcode.OK, exitcode.Partial, exitcode.Partial},
		{exitcode.Quota, exitcode.Transport, exitcode.Transport}, // the abort must reach tick's retry
		{exitcode.Transport, exitcode.Locked, exitcode.Transport},
		{exitcode.Transport, exitcode.Auth, exitcode.Auth},
		{exitcode.Partial, exitcode.Quota, exitcode.Quota},
	}
	for _, tt := range tests {
		if got := worse(tt.a, tt.b); got != tt.want {
			t.Errorf("worse(%d, %d) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

// A stale AUTH_FAILED marker while docker is down is a transport problem, not an auth one.
func TestDoctorDockerDown(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	if err := os.MkdirAll(filepath.Join(c.General.BaseDir, "state", "proxy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.General.BaseDir, "state", "proxy", "AUTH_FAILED"), []byte("AUTH_FAILED old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	err := doctor(context.Background(), c, &b)
	if exitcode.Code(err) != exitcode.Transport || !strings.Contains(b.String(), "FAIL  proxy: docker compose ps") ||
		!strings.Contains(b.String(), "WARN  auth: AUTH_FAILED old") || strings.Contains(b.String(), "FAIL  auth") {
		t.Errorf("doctor = %v:\n%s", err, b.String())
	}
}
