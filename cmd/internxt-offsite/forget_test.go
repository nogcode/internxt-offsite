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

func TestForgetAskNeedsTerminal(t *testing.T) {
	old := terminal
	t.Cleanup(func() { terminal = old })
	for _, flag := range []string{"--ask", "--force"} { // --force: its name in 0.4.0
		asked := false
		terminal = func() (io.ReadWriteCloser, error) { asked = true; return nil, errors.New("no tty") }
		c := testConfig(t, "data")
		if err := cmdForget(c, []string{flag}); exitcode.Code(err) != exitcode.Usage || !asked {
			t.Errorf("%s: %v, terminal asked for %v", flag, err, asked)
		}
		if ls, _ := os.ReadDir(c.General.BaseDir); len(ls) > 0 {
			t.Errorf("%s: base_dir touched: %v", flag, ls)
		}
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

func TestForgetConfirmedOnlyByTheExactPhrase(t *testing.T) {
	crit, bulk := config.Set{Name: "crit", Repo: "r1"}, config.Set{Name: "bulk", Repo: "r2"}
	for _, tt := range []struct {
		in         string
		crit, bulk bool
	}{
		{"forget crit 2\nforget bulk 7\n", true, true},
		{"forget crit 3\nyes\n", false, false},
		{"  forget crit 2 \r\n\nforget bulk 7\n", true, false},
		{"forget crit 2", false, false}, // EOF before the newline
		{"", false, false},
	} {
		f := &tty{Reader: strings.NewReader(tt.in)}
		ask := confirmAt(context.Background(), f)
		if c, b := ask(crit, 2, 4), ask(bulk, 7, 1); c != tt.crit || b != tt.bulk {
			t.Errorf("%q: confirmed crit %v, bulk %v", tt.in, c, b)
		}
		if out := f.out.String(); !strings.Contains(out, "forget crit 2") || !strings.Contains(out, "forget bulk 7") {
			t.Errorf("the prompts do not show what to type: %q", out)
		}
	}
}

func TestForgetPromptEndsOnCancel(t *testing.T) {
	r, w := io.Pipe() // nobody types: the read blocks until the tty closes
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ask := confirmAt(ctx, &tty{Reader: r})
	cancel()
	if ask(config.Set{Name: "crit"}, 2, 4) {
		t.Fatal("confirmed after Ctrl-C")
	}
}
