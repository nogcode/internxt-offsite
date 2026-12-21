package wizard

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

const minimal = `[general]
base_dir = "/srv/internxt-offsite"
monitored_folders = ["/srv"]
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "data"
repo = "main"
paths = ["/srv/data"]
[alerts]
type = "none"
`

const recipients = "[recovery_kit]\npublic_keys = [\"age1aaa\", \"age1ccc\"]\n"

// lines joins script lines into wizard input, one answer per line.
func lines(l ...string) string { return strings.Join(l, "\n") + "\n" }

// Menu keys; a text answer ends in "\n" of its own.
const (
	enter = "\n"
	down  = "j"
	up    = "k"
	back  = "q"
	space = " "
)

func keys(k ...string) string { return strings.Join(k, "") }

func rep(k string, n int) string { return strings.Repeat(k, n) }

// The main menu's rows, in order.
const (
	general = iota
	repos
	backupSets
	schedule
	bandwidth
	alerts
	recoveryKit
	internxtLogin
	save
	quit
)

// open chooses a main menu row from any other: back points at the last row, and down wraps.
func open(row int) string { return keys(back, rep(down, row+1), enter) }

// writeConfig writes data as a config file and returns its path.
func writeConfig(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, path, data, 0o600)
	return path
}

func TestRunCreatesAConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "config.toml")
	in := keys(
		open(general),
		enter, "relative\n", "/srv/my backup\n", "/srv/internxt-offsite\n", // refused twice
		down, enter, enter, "/srv\n", back, // monitored folders: add
		back,
		open(repos), // crit, main
		down, down, enter, "Bad_Name\n", "main\n", "extra\n", "\n",
		up, enter, down, enter, down, enter, // remove extra
		back,
		open(backupSets),
		enter, "data\n", down, enter, // add set, repo main
		rep(down, 3), enter, enter, "/etc\n", "/srv/data\n", back, // paths: add
		back, back,
		open(bandwidth), down, enter, "9\n", "3\n", back,
		open(alerts), enter, down, enter, back,
		open(save),
	)
	if err := Run(strings.NewReader(in), io.Discard, path, nil); err != nil {
		t.Fatal(err)
	}
	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := config.Default()
	want.General.BaseDir = "/srv/internxt-offsite"
	want.General.DriftRoots = []string{"/srv"}
	want.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}, "main": {Remote: "offsite/restic-main"}}
	want.Sets = []config.Set{{Name: "data", Repo: "main", Order: 1, Paths: []string{"/srv/data"}, HookTimeout: config.DefaultHookTimeout}}
	want.Bandwidth.Connections = 3
	want.Notify.Type = "none"
	if !reflect.DeepEqual(got, want) {
		t.Errorf("config = %+v\nwant %+v", got, want)
	}
}

// Every case saves, and nothing but the edit changes. A refused answer is asked
// again: were it taken, the next line would be read as menu keys.
func TestRunEdits(t *testing.T) {
	twoRepos := minimal + "[repos.a]\nremote = \"offsite/a\"\n" // a comes before main in the menu
	for _, tt := range []struct {
		name, existing, input string
		edit                  func(c *config.Config)
	}{
		{
			"the fields of a set", minimal,
			keys(
				open(backupSets), enter,
				rep(down, 5), space, // btrfs snapshot
				down, enter, "etc/hooks/pre.sh\n",
				down, down, enter, "1h\n", // hook timeout
				down, enter, "x\n", "10\n", // minimum files
				down, down, enter, "101\n", "10\n", // shrink limit
				down, space, down, enter, "30\n", "\n", "\n", "\n", // its own retention, daily 30
				back, back,
			),
			func(c *config.Config) {
				s := &c.Sets[0]
				s.Snapshot, s.PreHook, s.HookTimeout = "btrfs", "etc/hooks/pre.sh", config.Duration(time.Hour)
				s.Sanity.MinFiles, s.Sanity.MaxShrinkPct = 10, 10
				r := c.Retention.Default
				r.Daily = 30
				s.Retention = &r
			},
		},
		{
			"an invalid value of the file can be fixed", minimal + "[retention.default]\nweekly = -1\n",
			keys(open(general), rep(down, 4), enter, "\n", "-2\n", "4\n", "\n", "\n", back),
			func(c *config.Config) { c.Retention.Default.Weekly, c.RemoteErr = 4, nil },
		},
		{
			"a blank answer undoes a refused one", minimal,
			keys(open(general), enter, "relative\n", "\n", back),
			func(*config.Config) {},
		},
		{
			"the repo menu starts on the set's repo", twoRepos,
			keys(open(backupSets), enter, down, enter, enter, back, back),
			func(*config.Config) {},
		},
		{
			"alerts turned on get a URL file", minimal,
			keys(open(alerts), enter, up, enter, back),
			func(c *config.Config) { c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"} },
		},
		{
			"a secret key is refused as a public one", minimal,
			keys(open(recoveryKit), enter, enter, "AGE-SECRET-KEY-1X\n", "age1yubikey1qwerty\n", back, back), // gitleaks:allow (fake key: rejection test)
			func(c *config.Config) { c.Escrow.Recipients = []string{"age1yubikey1qwerty"} },
		},
		{
			"a list entry is replaced, and a blank keeps the next", minimal + recipients,
			keys(open(recoveryKit), enter, enter, "age1ddd\n", down, enter, "\n", back, back),
			func(c *config.Config) { c.Escrow.Recipients = []string{"age1ddd", "age1ccc"} },
		},
		{
			"a dash removes a list entry", minimal + recipients,
			keys(open(recoveryKit), enter, enter, "-\n", back, back),
			func(c *config.Config) { c.Escrow.Recipients = []string{"age1ccc"} },
		},
		{
			"arrows and esc", minimal, // ↓↓↓↓↑ → opens Schedule, ← leaves it, esc points at the last row
			"\x1b[B\x1b[B\x1b[B\x1b[B\x1b[A\x1b[C" + "\n0 5 * * *\n" + "\x1b[D" + "\x1b",
			func(c *config.Config) { c.Schedule.Run = "0 5 * * *" },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.existing)
			want, err := config.Load(path)
			if want == nil {
				t.Fatal(err)
			}
			tt.edit(want)
			if err := Run(strings.NewReader(tt.input+open(save)), io.Discard, path, nil); err != nil {
				t.Fatal(err)
			}
			got, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("config = %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestRunLeavesTheFileUnlessSaved(t *testing.T) {
	edit := keys(open(schedule), enter, "0 1 * * *\n", back)
	removeOnlySet := keys(open(backupSets), enter, up, up, enter, down, enter, back)
	for _, tt := range []struct {
		name, input string
		wantErr     error
	}{
		{"quit", edit + open(quit), nil},
		{"an invalid config is not saved", removeOnlySet + open(save) + open(quit), nil},
		{"input ends", edit, errEOF},
		{"Ctrl-C in a menu", edit + "\x03", errInterrupted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, minimal)
			if err := Run(strings.NewReader(tt.input), io.Discard, path, nil); !errors.Is(err, tt.wantErr) {
				t.Errorf("Run() = %v, want %v", err, tt.wantErr)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != minimal {
				t.Errorf("the file changed: %v\n%s", err, b)
			}
		})
	}
}

func TestRunRefusesAFileItCannotParse(t *testing.T) {
	err := Run(strings.NewReader(""), io.Discard, writeConfig(t, "[general\n"), nil)
	if exitcode.Code(err) != exitcode.Usage {
		t.Errorf("Run() = %v, want a usage error", err)
	}
}

// Only a set whose snapshots the deletion check would take for someone else's is named.
func TestStrange(t *testing.T) {
	before := []config.Set{{Name: "a", Repo: "main", Paths: []string{"/a", "/b"}}, {Name: "disk-only", Paths: []string{"/d"}}}
	for name, tt := range map[string]struct {
		after []config.Set
		want  bool
	}{
		"same":         {before, false},
		"path added":   {[]config.Set{{Name: "a", Repo: "main", Paths: []string{"/a", "/b", "/c"}}, {Name: "new"}}, false},
		"path dropped": {[]config.Set{{Name: "a", Repo: "main", Paths: []string{"/a"}}}, true},
		"renamed":      {[]config.Set{{Name: "z", Repo: "main", Paths: []string{"/a", "/b"}}}, true},
		"other repo":   {[]config.Set{{Name: "a", Repo: "crit", Paths: []string{"/a", "/b"}}}, true},
		"removed":      {nil, true},
	} {
		if got := strings.Join(strange(before, tt.after), ","); got != map[bool]string{true: "a"}[tt.want] {
			t.Errorf("%s: strange = %q, want a: %v", name, got, tt.want)
		}
	}
}

func TestSavingWarnsAboutARenamedSet(t *testing.T) {
	for newName, want := range map[string]bool{"files": true, "data": false} {
		path := writeConfig(t, minimal)
		var out strings.Builder
		if err := Run(strings.NewReader(keys(open(backupSets), enter, enter, newName+"\n", back, back, open(save))), &out, path, nil); err != nil {
			t.Fatal(err)
		}
		_, after, _ := strings.Cut(out.String(), path) // what follows the path of the file just written
		if strings.Contains(after, "data") != want {
			t.Errorf("renamed to %s: the old name is given: want %v:\n%s", newName, want, after)
		}
	}
}
