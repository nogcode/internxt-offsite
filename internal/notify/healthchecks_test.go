package notify

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ping is one request the fake Healthchecks server received.
type ping struct{ method, path, query, body string }

// pingLog records pings; codes[i] answers attempt i, the last code repeats (empty: 200).
type pingLog struct {
	mu    sync.Mutex
	pings []ping
	codes []int
}

func (l *pingLog) handle(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	l.pings = append(l.pings, ping{r.Method, r.URL.Path, r.URL.RawQuery, string(b)})
	code := http.StatusOK
	if n := len(l.pings); len(l.codes) > 0 {
		code = l.codes[min(n, len(l.codes))-1]
	}
	l.mu.Unlock()
	w.WriteHeader(code)
}

func (l *pingLog) last() ping {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pings[len(l.pings)-1]
}

func (l *pingLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.pings)
}

// hcFor returns a Healthchecks reading file, where BASE stands for srv, with fast retries and srv's TLS trust.
func hcFor(t *testing.T, srv *httptest.Server, file string) *Healthchecks {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hc.url")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(file, "BASE", srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := NewHealthchecks(p)
	if err != nil {
		t.Fatal(err)
	}
	h.client, h.timeout, h.backoff = srv.Client(), time.Second, time.Millisecond
	return h
}

func TestPingPaths(t *testing.T) {
	var l pingLog
	srv := httptest.NewTLSServer(http.HandlerFunc(l.handle))
	defer srv.Close()
	h := hcFor(t, srv, "daily BASE/d\nverify BASE/v\n")
	ctx := context.Background()
	tests := []struct {
		name string
		call func() error
		want ping
	}{
		{"start", func() error { return h.Start(ctx, CheckDaily, "rid1") }, ping{"POST", "/d/start", "rid=rid1", ""}},
		{"success", func() error { return h.Finish(ctx, CheckDaily, "rid1", 0) }, ping{"POST", "/d", "rid=rid1", "0"}},
		{"exit code", func() error { return h.Finish(ctx, CheckDaily, "rid1", 3) }, ping{"POST", "/d/3", "rid=rid1", "3"}},
		{"no exit code", func() error { return h.Finish(ctx, CheckDaily, "rid1", -1) }, ping{"POST", "/d/fail", "rid=rid1", ""}},
		{"own check", func() error { return h.Start(ctx, CheckVerify, "rid1") }, ping{"POST", "/v/start", "rid=rid1", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err != nil {
				t.Fatal(err)
			}
			if got := l.last(); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
	before := l.count()
	for _, check := range []string{"bogus", CheckSeed} { // unknown, and not in the file: never the daily URL
		if err := h.Finish(ctx, check, "rid1", 0); err == nil || l.count() != before {
			t.Errorf("check %s: err %v, pings %d -> %d; want error and no ping", check, err, before, l.count())
		}
	}
}

func TestRetries(t *testing.T) {
	tests := []struct {
		name     string
		codes    []int
		wantErr  bool
		attempts int
	}{
		{"ok first time", []int{200}, false, 1},
		{"5xx then ok", []int{503, 503, 200}, false, 3},
		{"429 then ok", []int{429, 200}, false, 2},
		{"5xx every time", []int{500}, true, 4},
		{"client error is not retried", []int{404}, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := pingLog{codes: tt.codes}
			srv := httptest.NewTLSServer(http.HandlerFunc(l.handle))
			defer srv.Close()
			h := hcFor(t, srv, "daily BASE/d\n")
			err := h.Start(context.Background(), CheckDaily, "rid")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if n := l.count(); n != tt.attempts {
				t.Fatalf("%d attempts, want %d", n, tt.attempts)
			}
		})
	}
}

// hang is a transport whose requests never get an answer: each one ends when its context does.
type hang struct{ attempts atomic.Int32 }

func (h *hang) RoundTrip(r *http.Request) (*http.Response, error) {
	h.attempts.Add(1)
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestTimeout: an attempt that hangs is cut by the per-attempt timeout and retried.
// No server and no handshake: only that timeout decides how many attempts there are.
func TestTimeout(t *testing.T) {
	tr := &hang{}
	h := &Healthchecks{
		urls: map[string]string{CheckDaily: "https://hc.invalid/d"}, known: checks, client: &http.Client{Transport: tr},
		timeout: 20 * time.Millisecond, retries: pingRetries, backoff: time.Millisecond,
	}
	// without the per-attempt timeout the first attempt would hang until this context ends: 1 attempt
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := h.Finish(ctx, CheckDaily, "rid", 1); err == nil {
		t.Fatal("want timeout error")
	}
	if n := tr.attempts.Load(); n != 4 {
		t.Errorf("%d attempts, want 4 (1 + 3 retries)", n)
	}
}

func TestErrorsNeverShowURL(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
	h := hcFor(t, srv, "daily BASE/s3cret-uuid\n")
	ctx := context.Background()
	errHTTP := h.Start(ctx, CheckDaily, "rid")
	srv.Close()
	errNet := h.Start(ctx, CheckDaily, "rid")
	for _, err := range []error{errHTTP, errNet} {
		if err == nil {
			t.Fatal("want error")
		}
		if s := err.Error(); strings.Contains(s, "s3cret-uuid") || strings.Contains(s, "https://") {
			t.Errorf("error leaks the ping URL: %q", s)
		}
	}
}

func TestParseURLs(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantErr string // "" means success
	}{
		{"all checks", "daily https://h/d\nverify https://h/v\nmonthly https://h/m\ntripwire https://h/t\nseed https://h/s\n", ""},
		{"comments, blanks, CRLF and trailing slash", "# ping URLs\n\ndaily https://h/d/\r\n", ""},
		{"daily required", "verify https://h/v\n", "no daily ping URL"},
		{"duplicate", "daily https://h/d\ndaily https://h/x\n", "line 2: duplicate check daily"},
		{"unknown check", "daily https://h/d\nweekly https://h/w\n", "line 2: unknown check"},
		{"url in the check column is not echoed", "https://h/SECRET daily\n", "line 1: unknown check"},
		{"one field", "daily\n", "line 1: want"},
		{"three fields", "daily https://h/d extra\n", "line 1: want"},
		{"not https", "daily http://h/d\n", "line 1: daily ping URL must be https"},
		{"not a URL", "daily notaurl\n", "line 1: daily ping URL must be https"},
		{"query", "daily https://h/d?x=1\n", "without query or fragment"},
		{"fragment", "daily https://h/d#f\n", "without query or fragment"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseURLs([]byte(tt.data), checks)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			case err != nil && strings.Contains(err.Error(), "SECRET"):
				t.Fatalf("error echoes the URL: %v", err)
			}
		})
	}
}

func TestNewHealthchecksFileMode(t *testing.T) {
	for _, tt := range []struct {
		mode os.FileMode
		ok   bool
	}{{0o600, true}, {0o400, true}, {0o640, false}, {0o644, false}, {0o604, false}} {
		p := filepath.Join(t.TempDir(), "hc.url")
		if err := os.WriteFile(p, []byte("daily https://h/d\n"), tt.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, tt.mode); err != nil { // bypass umask
			t.Fatal(err)
		}
		if _, err := NewHealthchecks(p); (err == nil) != tt.ok {
			t.Errorf("mode %v: err = %v, want ok %v", tt.mode, err, tt.ok)
		}
	}
	if _, err := NewHealthchecks(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("missing file: want error")
	}
}

func TestMissing(t *testing.T) {
	h := &Healthchecks{urls: map[string]string{CheckDaily: "https://h/d", CheckSeed: "https://h/s"}, known: checks}
	if got := strings.Join(h.Missing(), ","); got != "verify,monthly,tripwire" {
		t.Errorf("Missing = %s", got)
	}
}
