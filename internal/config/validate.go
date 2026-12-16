package config

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2/unstable"
	"github.com/robfig/cron/v3"
)

var (
	// NameRE is the rule for set and repo names.
	NameRE = regexp.MustCompile(`^[a-z0-9-]+$`)
	// SystemNever are paths no set may overlap; runtime re-checks them with symlinks resolved.
	SystemNever = []string{"/", "/etc", "/usr", "/root"}
	// ReservedTags are seed.TagPartial, seed.TagComplete and retention.KeepTag: a set named so would select other sets' snapshots in forget
	ReservedTags = []string{"seed-partial", "seed-complete", "pre-upgrade"}
	rateRE       = regexp.MustCompile(`^(?i:off|\d+(\.\d+)?[bkmgtp]?)$`)
	hhmmRE       = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)
	secretRE     = regexp.MustCompile(`(?i)\S*(hc-ping\.com|://\S*/ping/|AGE-SECRET-KEY-|://[^/@\s]*:[^/@\s]*@)\S*`) // /ping/ only in a URL: a set path may cross a dir named ping
	ageRE        = regexp.MustCompile(`^age1(yubikey1)?[qpzry9x8gf2tvdw0s3jn54khce6mua7l]+$`)
)

// redact hides secret-looking tokens; errors reach logs and terminals.
func redact(s string) string { return secretRE.ReplaceAllString(s, "<redacted>") }

// Validate checks c; every error names its key.
func (c *Config) Validate() error { return c.validate("", nil) }

type checker struct {
	file  string
	lines map[string]int
	errs  []error
}

func (v *checker) add(key, format string, args ...any) {
	msg := key + ": " + redact(fmt.Sprintf(format, args...))
	if l := v.line(key); l > 0 {
		msg = fmt.Sprintf("%s:%d: %s", v.file, l, msg)
	} else if v.file != "" {
		msg = v.file + ": " + msg
	}
	v.errs = append(v.errs, errors.New(msg))
}

// line finds key or its nearest parent ("set[1].paths[0]" -> "set[1].paths" -> "set[1]").
func (v *checker) line(key string) int {
	for {
		if l, ok := v.lines[key]; ok {
			return l
		}
		i := strings.LastIndexAny(key, ".[")
		if i < 0 {
			return 0
		}
		key = key[:i]
	}
}

func (c *Config) validate(file string, lines map[string]int) error {
	v := &checker{file: file, lines: lines}

	base := c.General.BaseDir
	// Lexical only: runtime must re-check with filepath.EvalSymlinks before backing up.
	never := slices.Clone(SystemNever)
	if isAbs(base) {
		never = append(never, base, filepath.Join(base, "secrets"))
	} else {
		v.add("general.base_dir", "must be a full path like /srv/photos, without \"..\" or a final \"/\", got %q", base)
	}
	if err := SplitSafe(base); err != nil {
		v.add("general.base_dir", "%v", err)
	}

	for _, f := range []struct {
		key   string
		paths []string
	}{{"general.monitored_folders", c.General.DriftRoots}, {"general.unmonitored_paths", c.General.DriftIgnore}} {
		for i, p := range f.paths {
			if !isAbs(p) {
				v.add(fmt.Sprintf("%s[%d]", f.key, i), "must be a full path like /srv/photos, without \"..\" or a final \"/\", got %q", p)
			}
		}
	}

	if len(c.General.DriftRoots) == 0 { // new top-level folders under these roots must be alerted
		v.add("general.monitored_folders", "list at least one folder to monitor (e.g. /srv): you get an alert when something directly inside it is in no set")
	}

	names := slices.Sorted(maps.Keys(c.Repos))
	for i, name := range names {
		k := "repos." + name
		if !NameRE.MatchString(name) {
			v.add(k, "use only a-z, 0-9 and - in the name")
		}
		r := c.Repos[name].Remote
		if !filepath.IsLocal(r) || filepath.Clean(r) != r || r == "." {
			v.add(k+".remote", "must be a folder inside the remote like offsite/photos, without a leading or final \"/\", got %q", r)
			continue
		}
		for _, o := range names[:i] {
			if or := c.Repos[o].Remote; Within(r, or) || Within(or, r) {
				v.add(k+".remote", "%q overlaps repo %s's remote %q", r, o, or)
			}
		}
	}

	for _, s := range []struct{ key, expr string }{
		{"schedule.backup", c.Schedule.Run},
		{"schedule.verify", c.Schedule.Verify},
		{"schedule.maintenance", c.Schedule.Maintenance},
	} {
		if err := checkCron(s.expr); err != nil {
			v.add(s.key, "invalid cron expression %q: %v", s.expr, err)
		}
	}

	if err := checkTimetable(c.Bandwidth.Timetable); err != nil {
		v.add("bandwidth.speed_limits", "%v", err)
	}
	if n := c.Bandwidth.Connections; n < 1 || n > 8 {
		v.add("bandwidth.connections", "must be 1..8, got %d", n)
	}
	if c.Seed.TrancheTarget <= 0 {
		v.add("initial_backup.batch_upload_time", "must be a positive duration")
	}
	v.keep("retention.default", c.Retention.Default)
	v.verify(c)

	if len(c.Sets) == 0 {
		v.add("set", "at least one [[set]] is required")
	}
	seen := map[string]bool{}
	for i, s := range c.Sets {
		k := fmt.Sprintf("set[%d]", i)
		if !NameRE.MatchString(s.Name) {
			v.add(k+".name", "use only a-z, 0-9 and -, got %q", s.Name)
		} else if slices.Contains(ReservedTags, s.Name) {
			v.add(k+".name", "%q is reserved by the tool: choose another name", s.Name)
		} else if seen[s.Name] {
			v.add(k+".name", "duplicate set name %q", s.Name)
		}
		seen[s.Name] = true
		if _, ok := c.Repos[s.Repo]; !ok {
			v.add(k+".repo", "unknown repo %q", s.Repo)
		}
		if len(s.Paths) == 0 {
			v.add(k+".paths", "at least one path is required")
		}
		for j, p := range s.Paths {
			pk := fmt.Sprintf("%s.paths[%d]", k, j)
			if !isAbs(p) {
				v.add(pk, "must be a full path like /srv/photos, without \"..\" or a final \"/\", got %q", p)
				continue
			}
			for _, n := range never {
				if Within(p, n) || Within(n, p) {
					v.add(pk, "%q overlaps never-backed-up path %q", p, n)
					break
				}
			}
		}
		for _, f := range []struct{ key, ref string }{
			{"exclude_file", s.ExcludeFile}, {"pre_hook", s.PreHook}, {"post_hook", s.PostHook},
		} {
			if f.ref != "" && !filepath.IsLocal(f.ref) {
				v.add(k+"."+f.key, "must be a path relative to base_dir without \"..\", got %q", f.ref)
			}
		}
		if s.Snapshot != "" && s.Snapshot != "btrfs" {
			v.add(k+".snapshot", "must be \"btrfs\" or empty, got %q", s.Snapshot)
		}
		if s.HookTimeout <= 0 {
			v.add(k+".hook_timeout", "must be a positive duration")
		}
		if s.Sanity.MinFiles < 0 {
			v.add(k+".expected_size.min_files", "must be >= 0")
		}
		if s.Sanity.MinBytes < 0 {
			v.add(k+".expected_size.min_bytes", "must be >= 0")
		}
		if p := s.Sanity.MaxShrinkPct; p < 0 || p > 100 {
			v.add(k+".expected_size.max_shrink_pct", "must be 0..100, got %d", p)
		}
		if s.Retention != nil {
			v.keep(k+".retention", *s.Retention)
		}
	}

	switch c.Notify.Type {
	case "healthchecks":
		if f := filepath.Clean(c.Notify.URLFile); !filepath.IsLocal(f) || !strings.HasPrefix(f, "secrets/") {
			v.add("alerts.ping_urls_file", "must be a file under secrets/, got %q", f)
		}
	case "none":
	default:
		v.add("alerts.type", "must be \"healthchecks\" or \"none\", got %q", c.Notify.Type)
	}
	if c.Notify.Payload != "" {
		v.add("alerts.payload", "no longer exists: delete the line")
	}
	for i, r := range c.Escrow.Recipients {
		if !ageRE.MatchString(r) {
			v.add(fmt.Sprintf("recovery_kit.public_keys[%d]", i), "not an age public key (age1... or age1yubikey1...)")
		}
	}

	strs(reflect.ValueOf(c).Elem(), "", func(key, s string) {
		if secretRE.MatchString(s) {
			v.add(key, "looks like an inline secret; store it in a file under secrets/")
		}
	})
	return errors.Join(v.errs...)
}

func (v *checker) keep(key string, k Keep) {
	for _, f := range []struct {
		name string
		n    int
	}{{"daily", k.Daily}, {"weekly", k.Weekly}, {"monthly", k.Monthly}, {"yearly", k.Yearly}} {
		if f.n < 0 {
			v.add(key+"."+f.name, "must be >= 0")
		}
	}
	if k == (Keep{}) {
		v.add(key, "at least one value must be > 0")
	}
}

// checkCron accepts exactly 5 fields and refuses day-of-month together with
// day-of-week, which cron ORs ("1-7 * 0" fires on days 1-7 and every Sunday).
func checkCron(expr string) error {
	f := strings.Fields(expr)
	if len(f) != 5 {
		return fmt.Errorf("want 5 fields, got %d", len(f))
	}
	unset := func(s string) bool { return s == "*" || s == "?" } // "*/2" restricts the field, so cron still ORs it
	if !unset(f[2]) && !unset(f[4]) {
		return errors.New("set the day of the month or the day of the week, not both: cron would run on either")
	}
	_, err := cron.ParseStandard(expr)
	return err
}

func isAbs(p string) bool { return filepath.IsAbs(p) && filepath.Clean(p) == p }

// SplitSafe refuses a base_dir restic would mangle in -o rclone.program=<base_dir>/bin/rclone:
// it reads -o as CSV (commas), then splits the value on Unicode spaces, quotes and backslashes.
func SplitSafe(base string) error {
	if strings.ContainsFunc(base, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune(`"'\,`, r) }) {
		return fmt.Errorf("must not contain whitespace, quotes, backslashes or commas: restic would split the rclone path on them, got %q", base)
	}
	return nil
}

// Within reports whether p is root or below it; "/" contains only itself here.
func Within(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}

// checkTimetable accepts "RATE" or space-separated "[DAY-]HH:MM,RATE" entries.
func checkTimetable(s string) error {
	f := strings.Fields(s)
	if len(f) == 0 {
		return errors.New("empty: write a rate (25M) or HH:MM,RATE entries")
	}
	if len(f) == 1 && !strings.Contains(f[0], ",") {
		return checkRate(f[0])
	}
	for _, e := range f {
		t, r, ok := strings.Cut(e, ",")
		if d, hm, dayed := strings.Cut(t, "-"); ok && dayed {
			if _, known := weekday(d); !known {
				return fmt.Errorf("entry %q: unknown day %q (Mon..Sun)", e, d)
			}
			t = hm
		}
		if !ok || !hhmmRE.MatchString(t) {
			return fmt.Errorf("entry %q: want [DAY-]HH:MM,RATE", e)
		}
		if err := checkRate(r); err != nil {
			return fmt.Errorf("entry %q: %w", e, err)
		}
	}
	return nil
}

// checkRate accepts a rate like 25M, 512k or off, optionally as up:down.
func checkRate(r string) error {
	parts := strings.Split(r, ":")
	if len(parts) > 2 {
		return fmt.Errorf("invalid rate %q", r)
	}
	for _, p := range parts {
		if !rateRE.MatchString(p) {
			return fmt.Errorf("invalid rate %q", r)
		}
	}
	return nil
}

// strs calls fn for every string in v with its TOML key path.
func strs(v reflect.Value, key string, fn func(key, s string)) {
	switch v.Kind() {
	case reflect.String:
		fn(key, v.String())
	case reflect.Pointer:
		if !v.IsNil() {
			strs(v.Elem(), key, fn)
		}
	case reflect.Slice:
		for i := range v.Len() {
			strs(v.Index(i), fmt.Sprintf("%s[%d]", key, i), fn)
		}
	case reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return strings.Compare(a.String(), b.String()) })
		for _, k := range keys {
			strs(v.MapIndex(k), join(key, k.String()), fn)
		}
	case reflect.Struct:
		for i := range v.NumField() {
			name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("toml"), ",")
			strs(v.Field(i), join(key, name), fn)
		}
	}
}

func join(prefix, k string) string {
	if prefix == "" {
		return k
	}
	return prefix + "." + k
}

// keyLines maps key paths ("general.base_dir", "set[0].expected_size.min_files") to
// their line in data, so validation errors can point into the file.
func keyLines(data []byte) map[string]int {
	m := map[string]int{}
	var p unstable.Parser
	p.Reset(data)
	prefix := ""
	arrays := map[string]int{}
	for p.NextExpression() {
		e := p.Expression()
		switch e.Kind {
		case unstable.Table:
			prefix = keyName(e.Key())
			m[prefix] = keyLine(&p, e)
		case unstable.ArrayTable:
			k := keyName(e.Key())
			prefix = fmt.Sprintf("%s[%d]", k, arrays[k])
			arrays[k]++
			m[prefix] = keyLine(&p, e)
		case unstable.KeyValue:
			addKeyValue(m, &p, prefix, e)
		}
	}
	return m
}

func addKeyValue(m map[string]int, p *unstable.Parser, prefix string, e *unstable.Node) {
	k := join(prefix, keyName(e.Key()))
	m[k] = keyLine(p, e)
	if val := e.Value(); val.Kind == unstable.InlineTable {
		for it := val.Children(); it.Next(); {
			addKeyValue(m, p, k, it.Node())
		}
	}
}

func keyName(it unstable.Iterator) string {
	var parts []string
	for it.Next() {
		parts = append(parts, string(it.Node().Data))
	}
	return strings.Join(parts, ".")
}

func keyLine(p *unstable.Parser, e *unstable.Node) int {
	it := e.Key()
	it.Next()
	return p.Shape(it.Node().Raw).Start.Line
}
