package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeAPI is a Healthchecks checks endpoint that upserts by slug.
type fakeAPI struct {
	mu     sync.Mutex
	checks map[string]map[string]any // slug -> last body
	posts  int
	code   int // answer every request with it when set
}

func (f *fakeAPI) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.code != 0 {
		w.WriteHeader(f.code)
		return
	}
	if r.Header.Get("X-Api-Key") != "rw-key" || r.Method != http.MethodPost || r.URL.Path != "/api/v3/checks/" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var b map[string]any
	if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	f.posts++
	if u, _ := b["unique"].([]any); len(u) != 1 || u[0] != "slug" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	name, _ := b["slug"].(string)
	code := http.StatusCreated
	if old, ok := f.checks[name]; ok {
		code = http.StatusOK
		for k, v := range b { // an update keeps the fields it does not send
			old[k] = v
		}
	} else {
		f.checks[name] = b
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"ping_url": "https://hc-ping.com/uuid-" + name})
}

func newAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{checks: map[string]map[string]any{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	oldURL, oldClient := apiURL, apiClient
	apiURL, apiClient = srv.URL+"/api/v3/checks/", srv.Client()
	t.Cleanup(func() { apiURL, apiClient = oldURL, oldClient })
	return f
}

func TestCreateChecks(t *testing.T) {
	f := newAPI(t)
	f.checks["ixo-daily"] = map[string]any{"name": "made by hand", "slug": "ixo-daily", "grace": float64(60)} // updated, not duplicated
	for range 2 {                                                                                             // the second call updates the same five checks
		data, err := CreateChecks(context.Background(), " rw-key\n")
		if err != nil {
			t.Fatal(err)
		}
		urls, err := parseURLs(data, checks)
		if err != nil || len(urls) != len(checks) || urls[CheckDaily] != "https://hc-ping.com/uuid-ixo-daily" {
			t.Fatalf("url file %q: %v", data, err)
		}
	}
	if len(f.checks) != len(checks) || f.posts != 2*len(checks) {
		t.Fatalf("%d checks after %d posts, want %d after %d", len(f.checks), f.posts, len(checks), 2*len(checks))
	}
	d := f.checks["ixo-daily"]
	if d["name"] != "ixo-daily" || d["timeout"] != float64(86400) || d["grace"] != float64(108000) || d["channels"] != "*" {
		t.Fatalf("daily = %v", d)
	}
	if m := f.checks["ixo-monthly"]; m["timeout"] != float64(31*86400) || m["grace"] != float64(7*86400) {
		t.Fatalf("monthly = %v", m)
	}

	if err := SetGrace(context.Background(), "rw-key", CheckDaily, DailyGrace); err != nil {
		t.Fatal(err)
	}
	if d := f.checks["ixo-daily"]; d["grace"] != float64(6*3600) || d["timeout"] != float64(86400) {
		t.Fatalf("daily after SetGrace = %v", d)
	}
}

func TestCreateChecksRefused(t *testing.T) {
	f := newAPI(t)
	_, err := CreateChecks(context.Background(), "read-only-key")
	if err == nil || !strings.Contains(err.Error(), "read-write key") || strings.Contains(err.Error(), "read-only-key") {
		t.Fatalf("err = %v", err)
	}
	f.code = http.StatusServiceUnavailable
	if err := SetGrace(context.Background(), "rw-key", CheckDaily, DailyGrace); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("err = %v", err)
	}
}
