package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const testPW = "test-webdav-pw"

// newTest returns a Proxy on a temp base_dir with the fake docker; its argv log path is returned too.
func newTest(t *testing.T) (*Proxy, string) {
	t.Helper()
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	for f, s := range map[string]string{"internxt.env": "INXT_USER='u'\n", "webdav.pw": testPW + "\n"} {
		if err := os.WriteFile(filepath.Join(base, "secrets", f), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	docker, err := filepath.Abs("testdata/docker")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(base, "docker.log")
	t.Setenv("FAKE_DOCKER_LOG", log)
	t.Setenv("FAKE_DOCKER_PS", "")
	t.Setenv("FAKE_DOCKER_OUT", "")
	t.Setenv("FAKE_DOCKER_RC", "0")
	return &Proxy{BaseDir: base, Image: "img@sha256:x", TrashMode: true, Docker: docker, URL: URL}, log
}

func readLog(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func writeMarker(t *testing.T, p *Proxy) string {
	t.Helper()
	m := filepath.Join(p.BaseDir, "state", "proxy", "AUTH_FAILED")
	if err := os.MkdirAll(filepath.Dir(m), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m, []byte("AUTH_FAILED 2026-01-01T00:00:00Z login failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	p, log := newTest(t)
	marker := writeMarker(t, p)
	if err := p.Up(ctx); err != nil {
		t.Fatal(err)
	}
	pre := "compose -p internxt-offsite -f " + filepath.Join(p.BaseDir, "etc", "compose.yaml")
	env := "BASE_DIR=" + p.BaseDir + "\nINXT_WEBDAV_IMAGE=img@sha256:x\nPROXY_TRASH_MODE=1\nWEBDAV_USERNAME=offsite\n"
	want := pre + " ps --all --format json\n" + env + pre + " up -d\n" + env
	if got := readLog(t, log); got != want {
		t.Errorf("up argv:\n%s\nwant:\n%s", got, want)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("stale AUTH_FAILED kept although the container was not running")
	}
	for _, d := range []string{"proxy-home", "state/proxy"} {
		if fi, err := os.Stat(filepath.Join(p.BaseDir, d)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi.Mode(), err)
		}
	}

	// running with AUTH_FAILED: the marker stays (no login loop)
	writeMarker(t, p)
	t.Setenv("FAKE_DOCKER_PS", `{"Service":"inxt-webdav","State":"running","Health":"unhealthy"}`)
	if err := p.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.AuthFailed(); !ok {
		t.Error("AUTH_FAILED of a running container removed")
	}

	if os.Getuid() != 0 {
		if err := os.Chmod(marker, 0); err != nil {
			t.Fatal(err)
		}
		if _, ok := p.AuthFailed(); !ok {
			t.Error("unreadable AUTH_FAILED not reported")
		}
	}

	_ = os.Remove(log)
	p.TrashMode = false
	if err := p.Down(ctx); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, log); !strings.HasPrefix(got, pre+" down\n") || !strings.Contains(got, "PROXY_TRASH_MODE=0\n") {
		t.Errorf("down argv: %s", got)
	}

	t.Setenv("FAKE_DOCKER_RC", "1")
	if err := p.Down(ctx); exitcode.Code(err) != exitcode.Transport {
		t.Errorf("failing docker: %v, want Transport", err)
	}
}

func TestUpMissingSecret(t *testing.T) {
	p, log := newTest(t)
	if err := os.Remove(filepath.Join(p.BaseDir, "secrets", "webdav.pw")); err != nil {
		t.Fatal(err)
	}
	if err := p.Up(context.Background()); err == nil || !strings.Contains(err.Error(), "webdav.pw") {
		t.Errorf("err = %v", err)
	}
	if readLog(t, log) != "" {
		t.Error("docker ran without the secret files")
	}
}

func TestParsePS(t *testing.T) {
	tests := []struct {
		in      string
		want    Status
		wantErr bool
	}{
		{"", Status{}, false},
		{`{"Service":"inxt-webdav","State":"running","Health":"healthy"}`, Status{"running", "healthy"}, false},
		{"{\"Service\":\"other\",\"State\":\"running\"}\n{\"Service\":\"inxt-webdav\",\"State\":\"exited\"}\n", Status{State: "exited"}, false},
		{`[{"Service":"inxt-webdav"}]`, Status{}, true},
	}
	for _, tt := range tests {
		got, err := parsePS([]byte(tt.in))
		if got != tt.want || (err != nil) != tt.wantErr {
			t.Errorf("parsePS(%q) = %v, %v; want %v, err %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestWaitReady(t *testing.T) {
	old := pollEvery
	pollEvery = 20 * time.Millisecond
	t.Cleanup(func() { pollEvery = old })

	server := func(code int) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			u, pw, ok := r.BasicAuth()
			if r.Method != "PROPFIND" || r.Header.Get("Depth") != "0" || !ok || u != User || pw != testPW {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(code)
		}))
		t.Cleanup(s.Close)
		return s.URL + "/"
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	tests := []struct {
		name   string
		url    string
		marker bool
		want   int
	}{
		{"ready", server(http.StatusMultiStatus), false, exitcode.OK},
		{"bad basic auth", server(http.StatusUnauthorized), false, exitcode.Auth},
		{"5xx until timeout", server(http.StatusBadGateway), false, exitcode.Transport},
		{"unreachable", closed.URL + "/", false, exitcode.Transport},
		{"AUTH_FAILED, WebDAV down", closed.URL + "/", true, exitcode.Auth},
		{"AUTH_FAILED, WebDAV 5xx", server(http.StatusBadGateway), true, exitcode.Auth},
		{"stale AUTH_FAILED after an outage, WebDAV ready", server(http.StatusMultiStatus), true, exitcode.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newTest(t)
			p.URL = tt.url
			if tt.marker {
				writeMarker(t, p)
			}
			err := p.WaitReady(context.Background(), 200*time.Millisecond)
			if got := exitcode.Code(err); got != tt.want {
				t.Errorf("WaitReady = %v (code %d), want code %d", err, got, tt.want)
			}
		})
	}
}

func TestWriteRcloneConf(t *testing.T) {
	rclone, err := filepath.Abs("../../.tools/bin/rclone")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rclone); err != nil {
		t.Skip("no .tools/bin/rclone: run make tools")
	}
	p, _ := newTest(t)
	p.Rclone = rclone
	if err := p.WriteRcloneConf(context.Background()); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(p.RcloneConf())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("rclone.conf: %v %v", fi, err)
	}
	b, _ := os.ReadFile(p.RcloneConf())
	conf := string(b)
	want := "[inxt]\ntype = webdav\nurl = http://127.0.0.1:3005/\nvendor = other\nuser = offsite\npass = "
	if !strings.HasPrefix(conf, want) || strings.Contains(conf, testPW) {
		t.Fatalf("rclone.conf:\n%s", conf)
	}
	obscured := strings.TrimSpace(strings.TrimPrefix(conf, want))
	out, err := exec.Command(rclone, "reveal", obscured).Output()
	if err != nil || strings.TrimSpace(string(out)) != testPW {
		t.Errorf("reveal = %q, %v; want the password without its newline", out, err)
	}
}

func TestCheckConfig(t *testing.T) {
	tests := []struct {
		name  string
		json  string
		trash bool
		ok    bool
	}{
		{"trash ok", `{"host":"0.0.0.0","customAuth":true,"deleteFilesPermanently":false,"password":"x"}`, true, true},
		{"permanent deletes", `{"host":"0.0.0.0","customAuth":true,"deleteFilesPermanently":true}`, true, false},
		{"key missing", `{"host":"0.0.0.0","customAuth":true}`, true, false},
		{"permanent allowed", `{"host":"0.0.0.0","customAuth":true,"deleteFilesPermanently":true}`, false, true},
		{"loopback host", `{"host":"127.0.0.1","customAuth":true,"deleteFilesPermanently":false}`, true, false},
		{"no custom auth", `{"host":"0.0.0.0","customAuth":false,"deleteFilesPermanently":false}`, true, false},
		{"garbage", `{`, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newTest(t)
			p.TrashMode = tt.trash
			d := filepath.Join(p.BaseDir, "proxy-home")
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "config.webdav.inxt"), []byte(tt.json), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := p.CheckConfig(); (err == nil) != tt.ok {
				t.Errorf("CheckConfig = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"0 B", 0, true},
		{"512 B", 512, true},
		{"1.50 KB", 1536, true},
		{"2.00 MB", 2 << 20, true},
		{"10.00 TB", 10 << 40, true},
		{"1.25 GiB", 1342177280, true},
		{"3 PB", 3 << 50, true},
		{"-", 0, false},
		{"", 0, false},
		{"10 TB free", 0, false},
		{"Infinity", 0, false},
		{"9999999 EB", 0, false},
	}
	for _, tt := range tests {
		got, err := ParseSize(tt.in)
		if got != tt.want || (err == nil) != tt.ok {
			t.Errorf("ParseSize(%q) = %d, %v; want %d, ok %v", tt.in, got, err, tt.want, tt.ok)
		}
	}
}

func TestCLI(t *testing.T) {
	ctx := context.Background()
	p, log := newTest(t)

	t.Setenv("FAKE_DOCKER_OUT", `{"success":true,"config":{"Email":"e","Used space":"1.00 TB","Available space":"10.00 TB"}}`)
	u, err := p.ConfigUsage(ctx)
	if err != nil || u != (Usage{Used: 1 << 40, Limit: 10 << 40}) {
		t.Errorf("ConfigUsage = %v, %v", u, err)
	}
	t.Setenv("FAKE_DOCKER_OUT", `{"success":true,"config":{"Used space":"-","Available space":"10.00 TB"}}`)
	if _, err := p.ConfigUsage(ctx); err == nil {
		t.Error(`ConfigUsage accepted "-"`)
	}
	t.Setenv("FAKE_DOCKER_OUT", `{"success":true,"config":{"Used space":"0 B","Available space":"0 B"}}`)
	if _, err := p.ConfigUsage(ctx); err == nil || !strings.Contains(err.Error(), "plan limit is 0 bytes") {
		t.Errorf("ConfigUsage with a zero limit: %v", err)
	}

	id := "0a1b2c3d-0000-4000-8000-123456789abc"
	t.Setenv("FAKE_DOCKER_OUT", `{"success":true,"list":{"folders":[{"uuid":"f1","plainName":"data","type":"folder"}],"files":[{"uuid":"a","plainName":"config","type":"","size":"155"},{"uuid":"b","plainName":"x","type":"bin","size":67108864}]}}`)
	l, err := p.List(ctx, id)
	if err != nil || len(l.Folders) != 1 || len(l.Files) != 2 || l.Files[0].Size != 155 || l.Files[1].Size != 64<<20 || l.Folders[0].PlainName != "data" {
		t.Errorf("List = %+v, %v", l, err)
	}
	if _, err := p.List(ctx, ""); err != nil {
		t.Errorf("List root: %v", err)
	}
	if _, err := p.List(ctx, "-p"); err == nil {
		t.Error("List accepted a non-UUID id")
	}

	t.Setenv("FAKE_DOCKER_OUT", `{"success":false,"message":"Folder not found"}`)
	t.Setenv("FAKE_DOCKER_RC", "1")
	if _, err := p.TrashList(ctx); err == nil || !strings.Contains(err.Error(), "Folder not found") {
		t.Errorf("TrashList failure = %v", err)
	}
	t.Setenv("FAKE_DOCKER_OUT", "")
	if _, err := p.TrashList(ctx); exitcode.Code(err) != exitcode.Transport {
		t.Errorf("TrashList without JSON = %v, want Transport", err)
	}

	got := readLog(t, log)
	for _, want := range []string{
		"exec inxt-webdav internxt config -x --json\n",
		"exec inxt-webdav internxt list -x --json -i " + id + "\n",
		"exec inxt-webdav internxt list -x --json\n",
		"exec inxt-webdav internxt trash-list -x --json\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("docker log lacks %q:\n%s", want, got)
		}
	}

	for _, cmd := range []string{"whoami", "login-legacy", "webdav", "trash-clear"} {
		if err := p.cli(ctx, &struct{}{}, cmd); err == nil || !strings.Contains(err.Error(), "not allowed") {
			t.Errorf("cli(%s) = %v, want refused", cmd, err)
		}
	}
	if strings.Contains(readLog(t, log), "whoami") {
		t.Error("whoami reached docker")
	}
}
