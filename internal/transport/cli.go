package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// cliAllowed is the whole out-of-band CLI surface. Never add whoami: it prints the mnemonic.
var cliAllowed = map[string]bool{"config": true, "list": true, "trash-list": true}

// cli runs "docker exec inxt-webdav internxt CMD -x --json ARGS" with the
// container's stored session and decodes its JSON into v.
func (p *Proxy) cli(ctx context.Context, v any, cmd string, args ...string) error {
	if !cliAllowed[cmd] {
		return fmt.Errorf("internxt %s: command not allowed", cmd)
	}
	a := append([]string{"exec", Container, "internxt", cmd, "-x", "--json"}, args...)
	out, runErr := exec.CommandContext(ctx, p.Docker, a...).Output() //nolint:gosec // allow-listed argv
	var r struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		if runErr != nil {
			return transportErr(fmt.Errorf("internxt %s: %w", cmd, runErr))
		}
		return fmt.Errorf("internxt %s: decode output: %w", cmd, err)
	}
	if !r.Success || runErr != nil {
		return fmt.Errorf("internxt %s failed: %s", cmd, r.Message)
	}
	if err := json.Unmarshal(out, v); err != nil {
		return fmt.Errorf("internxt %s: decode output: %w", cmd, err)
	}
	return nil
}

// Usage is the account usage in bytes, rounded by the CLI to 2 decimals of its unit
// (about 10 GiB at TB scale).
type Usage struct {
	Used  int64
	Limit int64
}

// ConfigUsage reads "Used space" and "Available space" (the plan limit) from config --json; a zero limit is an error.
func (p *Proxy) ConfigUsage(ctx context.Context) (Usage, error) {
	var r struct {
		Config map[string]string `json:"config"`
	}
	if err := p.cli(ctx, &r, "config"); err != nil {
		return Usage{}, err
	}
	used, err := ParseSize(r.Config["Used space"])
	if err != nil {
		return Usage{}, fmt.Errorf("internxt config: used space: %w", err)
	}
	limit, err := ParseSize(r.Config["Available space"])
	if err != nil {
		return Usage{}, fmt.Errorf("internxt config: available space: %w", err)
	}
	if limit <= 0 {
		return Usage{}, fmt.Errorf("internxt config: plan limit is %d bytes", limit)
	}
	return Usage{Used: used, Limit: limit}, nil
}

var sizeRE = regexp.MustCompile(`^(\d+(?:\.\d+)?) ?(?:([KMGTPE])i?)?B$`)

// ParseSize parses the CLI's human sizes ("512 B", "1.50 KB", "10.00 TB"), which
// are 1024-based whatever the label. "-" (usage not fetched) is an error.
func ParseSize(s string) (int64, error) {
	m := sizeRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("unparsable size %q", s)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("unparsable size %q: %w", s, err)
	}
	if m[2] != "" {
		n *= math.Pow(1024, float64(strings.Index("KMGTPE", m[2])+1))
	}
	if n >= math.MaxInt64 {
		return 0, fmt.Errorf("size %q overflows", s)
	}
	return int64(math.Round(n)), nil
}

// Item is a Drive file or folder from list or trash-list.
type Item struct {
	UUID      string
	PlainName string
	Type      string // file extension; "folder" or empty for folders
	Size      int64  // 0 for folders
}

// Listing is the content of a folder or of the trash.
type Listing struct {
	Folders []Item
	Files   []Item
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// List lists one Drive folder by UUID, or the root folder when folderUUID is empty.
func (p *Proxy) List(ctx context.Context, folderUUID string) (Listing, error) {
	if folderUUID == "" {
		return p.listing(ctx, "list")
	}
	if !uuidRE.MatchString(folderUUID) {
		return Listing{}, errors.New("internxt list: folder id must be a UUID")
	}
	return p.listing(ctx, "list", "-i", folderUUID)
}

// TrashList lists the Drive trash.
func (p *Proxy) TrashList(ctx context.Context) (Listing, error) {
	return p.listing(ctx, "trash-list")
}

func (p *Proxy) listing(ctx context.Context, cmd string, args ...string) (Listing, error) {
	type wire struct {
		UUID      string      `json:"uuid"`
		PlainName string      `json:"plainName"`
		Type      string      `json:"type"`
		Size      json.Number `json:"size"` // the Drive API sends a string or a number
	}
	var r struct {
		List struct{ Folders, Files []wire } `json:"list"`
	}
	if err := p.cli(ctx, &r, cmd, args...); err != nil {
		return Listing{}, err
	}
	conv := func(ws []wire) ([]Item, error) {
		items := make([]Item, len(ws))
		for i, w := range ws {
			items[i] = Item{UUID: w.UUID, PlainName: w.PlainName, Type: w.Type}
			if w.Size != "" {
				n, err := w.Size.Int64()
				if err != nil {
					return nil, fmt.Errorf("internxt %s: size of %s: %w", cmd, w.UUID, err)
				}
				items[i].Size = n
			}
		}
		return items, nil
	}
	var l Listing
	var err error
	if l.Folders, err = conv(r.List.Folders); err != nil {
		return Listing{}, err
	}
	if l.Files, err = conv(r.List.Files); err != nil {
		return Listing{}, err
	}
	return l, nil
}
