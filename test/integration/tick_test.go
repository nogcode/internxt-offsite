//go:build integration

package integration

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
)

// TestTickNotify is M6 Done: a tick pings /start and then /<exit code> with
// the code as the only body, plus the tripwire and seed checks, and no ping
// carries a set name or a path.
func TestTickNotify(t *testing.T) {
	addr := engFreeAddr(t)
	x, base, src := runSetup(t, addr)
	engStartStandIn(t, filepath.Join(base, "bin", "rclone"), t.TempDir(), addr, "offsite", runPass)
	var mu sync.Mutex
	var pings []string // "<path>?<query> <body>"
	hc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		pings = append(pings, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+string(b))
		mu.Unlock()
	}))
	defer hc.Close()
	ca := filepath.Join(t.TempDir(), "hc.pem")
	runWrite(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hc.Certificate().Raw})), 0o600)
	x.env = append(x.env, "SSL_CERT_FILE="+ca) // the subprocess trusts only the test server
	var urls strings.Builder
	for _, check := range []string{"daily", "tripwire", "seed", "verify", "monthly"} {
		urls.WriteString(check + " " + hc.URL + "/ping/" + check + "\n")
	}
	runWrite(t, filepath.Join(base, "secrets", "hc.url"), urls.String(), 0o600)
	runWrite(t, x.cfg, strings.Replace(runConfig(base, src, "00:00,100M 23:59,100M"),
		`type = "none"`, "type = \"healthchecks\"\nurl_file = \"secrets/hc.url\"", 1), 0o600)
	for _, r := range []string{"crit", "main"} {
		code, out := x.run("init", r)
		runExpect(t, "init "+r, code, out, 0)
	}
	seedSchedule(t, base)

	code, out := x.run("tick") // the empty set fails its sanity band: exit 3
	runExpect(t, "tick", code, out, 3, "OK    set crit: snapshot", "FAIL  set empty: sanity")
	mu.Lock()
	defer mu.Unlock()
	t.Logf("pings:\n%s", strings.Join(pings, "\n"))
	uuid := `[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`
	start := slices.IndexFunc(pings, regexp.MustCompile(`^POST /ping/daily/start\?rid=`+uuid+` $`).MatchString)
	finish := slices.IndexFunc(pings, regexp.MustCompile(`^POST /ping/daily/3\?rid=`+uuid+` 3$`).MatchString)
	if start < 0 || finish < start || pings[start][len("POST /ping/daily/start"):][:41] != pings[finish][len("POST /ping/daily/3"):][:41] {
		t.Fatalf("daily pings: start %d, finish %d, want /start then /3 with one rid", start, finish)
	}
	for _, want := range []string{`^POST /ping/tripwire\?rid=` + uuid + ` 0$`, `^POST /ping/seed\?rid=` + uuid + ` 0$`} {
		if !slices.ContainsFunc(pings, regexp.MustCompile(want).MatchString) {
			t.Errorf("no ping matching %s", want)
		}
	}
	for _, p := range pings {
		for _, secret := range []string{"crit", "main", "empty", base, src} {
			if strings.Contains(p, secret) {
				t.Errorf("ping %q carries %q", p, secret)
			}
		}
	}
	if len(pings) != 5 { // daily start and finish, tripwire, a seed ping per landed tranche (crit, main)
		t.Errorf("%d pings, want 5", len(pings))
	}

	// a seeded set's incremental keeps the seed check green only once every set is seeded
	seedPing := regexp.MustCompile(`^POST /ping/seed\?rid=` + uuid + ` 0$`).MatchString
	for _, seeded := range []bool{false, true} { // empty is still seeding, then marked seed-complete
		if seeded {
			runWrite(t, filepath.Join(base, "state", "seed", "empty.json"), `{"k":1,"n":1}`, 0o600)
		}
		pings = nil
		mu.Unlock()
		code, out = x.run("run", "crit")
		mu.Lock()
		runExpect(t, "steady run", code, out, 0, "OK    set crit: snapshot")
		if slices.ContainsFunc(pings, seedPing) != seeded {
			t.Errorf("steady run, all sets seeded %v: seed ping %v in\n%s", seeded, !seeded, strings.Join(pings, "\n"))
		}
	}
}
