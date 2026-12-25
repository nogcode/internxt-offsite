package notify

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// fakeAPI is a Healthchecks checks endpoint that upserts by slug.
type fakeAPI struct {
	mu     sync.Mutex
	checks map[string]map[string]any // slug -> last body
	code   int                       // answer every request with it when set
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

// times returns the period and grace of a check as the server holds them, in seconds.
func (f *fakeAPI) times(check string) (period, grace any) {
	c := f.checks[CheckName(check)]
	return c["timeout"], c["grace"]
}

func TestCreateChecksUpdatesInsteadOfDuplicating(t *testing.T) {
	f := newAPI(t)
	f.checks[CheckName(CheckDaily)] = map[string]any{"name": "made by hand", "grace": float64(60)}
	for range 2 {
		data, err := CreateChecks(context.Background(), " rw-key\n")
		if err != nil {
			t.Fatal(err)
		}
		urls, err := parseURLs(data, checks)
		if err != nil || len(urls) != len(checks) {
			t.Fatalf("url file %q: %v", data, err)
		}
		for c, u := range urls {
			if u != "https://hc-ping.com/uuid-"+CheckName(c) {
				t.Errorf("%s has the ping URL %s", c, u)
			}
		}
	}
	if len(f.checks) != len(checks) {
		t.Errorf("%d checks in the project, want %d", len(f.checks), len(checks))
	}
	for name, c := range f.checks {
		if c["name"] != name || c["channels"] != "*" { // without channels nobody gets the alert
			t.Errorf("%s = %v", name, c)
		}
	}
	if _, grace := f.times(CheckDaily); grace != SeedGrace.Seconds() {
		t.Errorf("daily grace %v, want the seed's", grace)
	}
}

func TestSyncFitsTheChecksToTheConfig(t *testing.T) {
	f := newAPI(t)
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	c.Schedule.Verify = "0 6 * * 1,4" // at most 4 days apart
	c.Disk = &config.Disk{Schedule: "30 2 * * *"}
	want := Wanted(c, DailyGrace)
	if err := Sync(t.Context(), "rw-key", c, want); err != nil {
		t.Fatal(err)
	}
	for check, days := range map[string]int{CheckDaily: 1, CheckVerify: 4, CheckDisk: 1} {
		if p, _ := f.times(check); p != float64(days*24*60*60) {
			t.Errorf("%s period %v, want %d days", check, p, days)
		}
	}
	if _, g := f.times(CheckDaily); g != DailyGrace.Seconds() {
		t.Errorf("daily grace %v", g)
	}
	for name, newN := range map[string]func() (Notifier, error){
		"remote": func() (Notifier, error) { return New(c.Notify, c.General.BaseDir) },
		"disk":   func() (Notifier, error) { return NewDisk(c.Notify, "", c.General.BaseDir) },
	} {
		if n, err := newN(); n == nil || err != nil || len(n.(*Healthchecks).Missing()) != 0 {
			t.Errorf("%s pings: %v, %v", name, n, err)
		}
	}
	var have map[string]Times
	if err := state.Read(filepath.Join(c.General.BaseDir, Synced), &have); err != nil || !maps.Equal(have, want) {
		t.Errorf("recorded %v, %v", have, err)
	}

	f.code = http.StatusServiceUnavailable
	c.Disk.Schedule = "" // only by hand: nothing to expect of it
	if want = Wanted(c, DailyGrace); want[CheckDisk] != (Times{}) {
		t.Errorf("disk copy by hand: %v", want[CheckDisk])
	}
	if err := Sync(t.Context(), "rw-key", c, want); err == nil {
		t.Error("503: want an error")
	}
	if err := state.Read(filepath.Join(c.General.BaseDir, Synced), &have); err != nil || maps.Equal(have, want) {
		t.Errorf("a failure was recorded as done: %v, %v", have, err)
	}
}

func TestAPIFailureIsAnErrorWithoutTheKey(t *testing.T) {
	newAPI(t)
	if _, err := CreateChecks(context.Background(), "read-only-key"); err == nil || strings.Contains(err.Error(), "read-only-key") {
		t.Errorf("refused key: %v", err)
	}
}
