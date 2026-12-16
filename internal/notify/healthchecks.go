package notify

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Healthchecks pings a check's URL: <url>/start, then the outcome. The URLs are secrets.
type Healthchecks struct {
	urls    map[string]string // check -> ping URL without a trailing slash
	known   []string          // the checks its file may name
	client  *http.Client
	timeout time.Duration // per attempt
	retries int           // after the first attempt
	backoff time.Duration // before the first retry, doubled for each later one
}

const (
	pingTimeout = 10 * time.Second
	pingRetries = 3
	pingBackoff = time.Second
)

// NewHealthchecks reads the ping URLs from the file at path, which must be no looser than 0600.
func NewHealthchecks(path string) (*Healthchecks, error) { return newHealthchecks(path, checks) }

func newHealthchecks(path string, known []string) (*Healthchecks, error) {
	data, err := readURLFile(path)
	if err != nil {
		return nil, err
	}
	urls, err := parseURLs(data, known)
	if err != nil {
		return nil, fmt.Errorf("ping_urls_file: %w", err)
	}
	return &Healthchecks{urls: urls, known: known, client: &http.Client{}, timeout: pingTimeout, retries: pingRetries, backoff: pingBackoff}, nil
}

// Missing returns the checks the file has no ping URL for: they are never pinged.
func (h *Healthchecks) Missing() []string {
	var m []string
	for _, c := range h.known {
		if _, ok := h.urls[c]; !ok {
			m = append(m, c)
		}
	}
	return m
}

// Start pings <url>/start?rid=<runID>, with an empty body.
func (h *Healthchecks) Start(ctx context.Context, check, runID string) error {
	return h.ping(ctx, check, runID, "/start", "")
}

// Finish pings <url>?rid= on success, <url>/<code>?rid= on a failure with an exit
// code, and <url>/fail?rid= when there is none. The body is the exit code only.
func (h *Healthchecks) Finish(ctx context.Context, check, runID string, exitCode int) error {
	path, body := "", "0"
	switch {
	case exitCode < 0:
		path, body = "/fail", ""
	case exitCode > 0:
		path, body = "/"+strconv.Itoa(exitCode), strconv.Itoa(exitCode)
	}
	return h.ping(ctx, check, runID, path, body)
}

// ping POSTs body and retries transport errors, 429 and 5xx with doubling backoff.
func (h *Healthchecks) ping(ctx context.Context, check, runID, path, body string) error {
	base, err := h.pingURL(check)
	if err != nil {
		return err
	}
	u := base + path + "?rid=" + url.QueryEscape(runID)
	for attempt := 0; ; attempt++ {
		retry, err := h.try(ctx, u, body)
		if err == nil {
			return nil
		}
		if !retry || attempt == h.retries {
			return fmt.Errorf("healthchecks %s%s: %w", check, path, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("healthchecks %s%s: %w", check, path, ctx.Err())
		case <-time.After(h.backoff << attempt):
		}
	}
}

// try makes one attempt; retry reports whether a later attempt may succeed.
func (h *Healthchecks) try(ctx context.Context, u, body string) (retry bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, h.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(body))
	if err != nil {
		return false, scrub(err)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return true, scrub(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode/100 == 2 {
		return false, nil
	}
	return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500, fmt.Errorf("HTTP %d", resp.StatusCode)
}

// pingURL returns the URL for check. A check the file does not name is not
// pinged: falling back to daily would turn a red daily check green.
func (h *Healthchecks) pingURL(check string) (string, error) {
	if !slices.Contains(h.known, check) {
		return "", fmt.Errorf("unknown check %q", check)
	}
	if u, ok := h.urls[check]; ok {
		return u, nil
	}
	return "", fmt.Errorf("no %s ping URL in ping_urls_file; not pinged", check)
}

// readURLFile reads path, which must be a regular file no looser than 0600 (doctor checks secrets the same way).
func readURLFile(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // path is built from base_dir and ping_urls_file, which config keeps under secrets/
	if err != nil {
		return nil, fmt.Errorf("ping_urls_file: %w", err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("ping_urls_file: %w", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&^0o600 != 0 {
		return nil, fmt.Errorf("ping_urls_file %s: must be a regular file with mode 0600, is %v", path, fi.Mode())
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("ping_urls_file: %w", err)
	}
	return data, nil
}

// parseURLs reads "<check> <https-url>" lines of the checks known, the first one
// required; blank lines and # comments are skipped. Errors never echo a line,
// because a misplaced ping URL is a secret.
func parseURLs(data []byte, known []string) (map[string]string, error) {
	urls := map[string]string{}
	n := 0
	for line := range strings.Lines(string(data)) {
		n++
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want \"<check> <ping-url>\"", n)
		}
		check, u := f[0], f[1]
		if !slices.Contains(known, check) {
			return nil, fmt.Errorf("line %d: unknown check (want one of %s)", n, strings.Join(known, ", "))
		}
		if _, dup := urls[check]; dup {
			return nil, fmt.Errorf("line %d: duplicate check %s", n, check)
		}
		if !validPingURL(u) {
			return nil, fmt.Errorf("line %d: %s ping URL must be https, without query or fragment", n, check)
		}
		urls[check] = strings.TrimSuffix(u, "/")
	}
	if _, ok := urls[known[0]]; !ok {
		return nil, fmt.Errorf("no %s ping URL", known[0])
	}
	return urls, nil
}

// validPingURL accepts an https URL with no query or fragment, since the ping adds its own query.
func validPingURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.RawQuery == "" && u.Fragment == ""
}

// scrub drops the URL that net/http puts into its errors; the URL holds the secret.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
