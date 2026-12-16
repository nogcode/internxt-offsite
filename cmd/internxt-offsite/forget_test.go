package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func TestForgetForceNeedsTerminal(t *testing.T) {
	old := terminal
	t.Cleanup(func() { terminal = old })
	terminal = func() (io.ReadWriteCloser, error) { return nil, errors.New("no tty") }
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	if err := cmdForget(c, []string{"--force"}); exitcode.Code(err) != exitcode.Usage || !strings.Contains(err.Error(), "needs a terminal") {
		t.Fatalf("err = %v, want usage error", err)
	}
	if ents, _ := os.ReadDir(c.General.BaseDir); len(ents) > 0 {
		t.Fatalf("base_dir touched: %v", ents)
	}
}

// tty is a terminal fake: the person types in, prompts land in out.
type tty struct {
	io.Reader
	out bytes.Buffer
}

func (f *tty) Write(p []byte) (int, error) { return f.out.Write(p) }

func (f *tty) Close() error {
	if c, ok := f.Reader.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

func TestConfirmAt(t *testing.T) {
	crit, bulk := config.Set{Name: "crit", Repo: "r1"}, config.Set{Name: "bulk", Repo: "r2"}
	tests := []struct {
		in   string
		want []bool // crit then bulk
	}{
		{"forget crit 2\nforget bulk 7\n", []bool{true, true}},
		{"forget crit 3\nyes\n", []bool{false, false}},
		{"  forget crit 2 \r\n\nforget bulk 7\n", []bool{true, false}},
		{"forget crit 2", []bool{false, false}}, // EOF before the newline
		{"", []bool{false, false}},
	}
	for _, tt := range tests {
		f := &tty{Reader: strings.NewReader(tt.in)}
		ask := confirmAt(context.Background(), f)
		got := []bool{ask(crit, 2, 4), ask(bulk, 7, 1)}
		if got[0] != tt.want[0] || got[1] != tt.want[1] {
			t.Errorf("%q: confirmed %v, want %v", tt.in, got, tt.want)
		}
		if !strings.Contains(f.out.String(), `set crit (repo r1): 2 snapshots would be deleted for good and 4 kept`) || !strings.Contains(f.out.String(), `Type "forget bulk 7"`) {
			t.Errorf("prompts = %q", f.out.String())
		}
	}
}

func TestConfirmAtCancel(t *testing.T) {
	r, w := io.Pipe() // nobody types: the read blocks until the tty closes
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ask := confirmAt(ctx, &tty{Reader: r})
	cancel()
	if ask(config.Set{Name: "crit"}, 2, 4) {
		t.Fatal("confirmed after Ctrl-C")
	}
}
