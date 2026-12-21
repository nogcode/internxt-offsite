package notify

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

// hcFor returns a Healthchecks reading file, where BASE stands for srv, with a short backoff and srv's TLS trust.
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
	h.client, h.backoff = srv.Client(), time.Millisecond
	return h
}

func TestPingReportsTheOutcomeToItsCheck(t *testing.T) {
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

func TestPingRetriesOnlyWhatMayPass(t *testing.T) {
	tests := []struct {
		name     string
		codes    []int
		wantErr  bool
		attempts int
	}{
		{"ok first time", []int{200}, false, 1},
		{"5xx then ok", []int{503, 503, 200}, false, 3},
		{"429 then ok", []int{429, 200}, false, 2},
		{"5xx every time", []int{500}, true, 1 + pingRetries},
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

// An attempt that hangs is cut by the per-attempt timeout and retried.
// No server and no handshake: only that timeout decides how many attempts there are.
func TestHungPingIsCutAndRetried(t *testing.T) {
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
	if n := tr.attempts.Load(); n != 1+pingRetries {
		t.Errorf("%d attempts, want %d", n, 1+pingRetries)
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
	const daily = "https://h/SECRET"
	tests := []struct {
		name, data string
		want       map[string]string // nil: refused
	}{
		{"one URL per check", "daily " + daily + "\nseed https://h/s\n", map[string]string{CheckDaily: daily, CheckSeed: "https://h/s"}},
		{"comments, blanks, CRLF and trailing slash", "# ping URLs\n\ndaily " + daily + "/\r\n", map[string]string{CheckDaily: daily}},
		{"daily required", "verify " + daily + "\n", nil},
		{"duplicate", "daily https://h/d\ndaily " + daily + "\n", nil},
		{"unknown check", "daily https://h/d\nweekly " + daily + "\n", nil},
		{"columns swapped", daily + " daily\n", nil},
		{"one field", "daily https://h/d\n" + daily + "\n", nil},
		{"three fields", "daily " + daily + " extra\n", nil},
		{"not https", "daily http://h/SECRET\n", nil},
		{"not a URL", "daily SECRET\n", nil},
		{"query", "daily " + daily + "?x=1\n", nil},
		{"fragment", "daily " + daily + "#f\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseURLs([]byte(tt.data), checks)
			if (err != nil) != (tt.want == nil) || !maps.Equal(got, tt.want) {
				t.Fatalf("got %v, %v; want %v", got, err, tt.want)
			}
			if err != nil && strings.Contains(err.Error(), "SECRET") {
				t.Errorf("the error echoes the URL: %v", err)
			}
		})
	}
}

func TestURLFileOthersCanReadIsRefused(t *testing.T) {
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

func TestMissingNamesTheChecksWithoutURL(t *testing.T) {
	h := &Healthchecks{urls: map[string]string{checks[0]: "https://h/a", checks[2]: "https://h/c"}, known: checks[:4]}
	if got := h.Missing(); !slices.Equal(got, []string{checks[1], checks[3]}) {
		t.Errorf("Missing = %q", got)
	}
}
