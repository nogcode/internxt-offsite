package config

import (
	"bytes"

	"github.com/pelletier/go-toml/v2/unstable"
)

// renamed maps the keys of 0.4.0 and older to today's names: parent (already
// renamed) and old name to the new one. Load still accepts them; the wizard
// writes only the new ones.
var renamed = map[string]string{
	"seed": "initial_backup", "escrow": "recovery_kit", "notify": "alerts",
	"general.drift_roots": "monitored_folders", "general.drift_ignore": "unmonitored_paths",
	"schedule.run":                  "backup",
	"bandwidth.timetable":           "speed_limits",
	"initial_backup.tranche_target": "batch_upload_time",
	"set.sanity":                    "expected_size",
	"alerts.url_file":               "ping_urls_file",
	"recovery_kit.recipients":       "public_keys",
	"verify.seed_lag_weeks":         "max_unverified_weeks",
	"verify.subset_t":               "reread_cycle_weeks",
	"verify.full_read":              "full_reread_repos",
	"verify.drill_files":            "restore_test_files",
	"verify.drill_bytes":            "restore_test_max_bytes",
}

// removed are the keys of older versions that do nothing now. Load skips them, since an
// error would stop the copies of an existing install; the wizard does not write them back.
var removed = []string{"general.monitored_folders", "general.unmonitored_paths"}

// renameKeys rewrites the old keys in data, line by line the same, so errors
// still point into the file. With both names present the decoder finds the key twice.
func renameKeys(data []byte) []byte {
	var out bytes.Buffer
	last := 0
	// key renames the parts of a key below prefix and returns its new full name
	key := func(prefix string, it unstable.Iterator) string {
		for it.Next() {
			n := it.Node()
			name := string(n.Data)
			if to, ok := renamed[join(prefix, name)]; ok {
				off := int(n.Raw.Offset)
				out.Write(data[last:off])
				out.WriteString(to)
				last, name = off+int(n.Raw.Length), to
			}
			prefix = join(prefix, name)
		}
		return prefix
	}
	var value func(prefix string, e *unstable.Node)
	value = func(prefix string, e *unstable.Node) {
		k := key(prefix, e.Key())
		if v := e.Value(); v.Kind == unstable.InlineTable {
			for it := v.Children(); it.Next(); {
				value(k, it.Node())
			}
		}
	}
	var p unstable.Parser
	p.Reset(data)
	prefix := ""
	for p.NextExpression() {
		switch e := p.Expression(); e.Kind {
		case unstable.Table, unstable.ArrayTable:
			prefix = key("", e.Key())
		case unstable.KeyValue:
			value(prefix, e)
		}
	}
	out.Write(data[last:]) // after a syntax error too: the decoder reports it
	return out.Bytes()
}
