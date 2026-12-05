package wizard

import (
	"io"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// openPTY returns a pty's master, its slave opened blocking (as a shell hands
// stdin over) and an ioctl on the master, which answers for the slave.
func openPTY(t *testing.T) (ptmx, tty *os.File, ioctl func(req uint, arg unsafe.Pointer)) {
	t.Helper()
	ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	ioctl = func(req uint, arg unsafe.Pointer) {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), uintptr(req), uintptr(arg)); e != 0 {
			t.Fatal(e)
		}
	}
	var n uint32
	ioctl(syscall.TIOCSPTLCK, unsafe.Pointer(&n)) // unlock the slave
	ioctl(syscall.TIOCGPTN, unsafe.Pointer(&n))
	fd, err := syscall.Open("/dev/pts/"+strconv.Itoa(int(n)), syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	return ptmx, os.NewFile(uintptr(fd), "tty"), ioctl
}

// TestPickScroll: on a terminal shorter than the menu, pick shows only the rows
// that fit, keeps the cursor among them and erases exactly what it drew.
func TestPickScroll(t *testing.T) {
	ptmx, tty, ioctl := openPTY(t)
	defer ptmx.Close()
	defer tty.Close()
	ioctl(syscall.TIOCSWINSZ, unsafe.Pointer(&[4]uint16{8, 40})) // 8 rows: 5 menu rows fit
	go func() { _, _ = io.Copy(io.Discard, ptmx) }()
	rows := make([]string, 20)
	for i := range rows {
		rows[i] = "row" + strconv.Itoa(i)
	}
	var out strings.Builder
	if _, err := ptmx.WriteString(strings.Repeat("j", 7) + "kk\r"); err != nil {
		t.Fatal(err)
	}
	if got := newWiz(tty, &out).pick("title", rows, 0); got != 5 {
		t.Errorf("pick() = %d, want 5", got)
	}
	frames := strings.Split(out.String(), "\x1b[7A\x1b[J") // each redraw erases title + 5 rows + hint
	if len(frames) != 11 {                                 // the first draw, 9 keys, and nothing after the last erase
		t.Fatalf("%d frames, want 11:\n%q", len(frames), out.String())
	}
	for i, want := range []string{
		0: "title\r\n› row0\r\n  row1\r\n  row2\r\n  row3\r\n  row4\r\n1/20 · ",
		7: "title\r\n  row3\r\n  row4\r\n  row5\r\n  row6\r\n› row7\r\n8/20 · ",
		9: "title\r\n  row3\r\n  row4\r\n› row5\r\n  row6\r\n  row7\r\n6/20 · ",
	} {
		if want != "" && !strings.Contains(frames[i], want) {
			t.Errorf("frame %d = %q, want %q", i, frames[i], want)
		}
	}
}

// TestLoginTerminal: on a terminal the password is read without echo and whole,
// edge spaces are refused, and echo is back on afterwards.
func TestLoginTerminal(t *testing.T) {
	for _, tt := range []struct{ name, pass, rest, wantStdin, wantScreen string }{
		{
			name: "no echo", pass: "hunter2", rest: "123456\nq\n", wantStdin: "me@example.com\ny\nhunter2\nhunter2\nn\n123456\n",
			wantScreen: "email> password> \n2FA code (blank if the account has none)>   logging in...\n  login OK\n",
		},
		{name: "edge spaces", pass: " hunter2", rest: "q\nq\n", // the second q ends a wizard that went on to ask the code
			wantScreen: "email> password> \n  login not started: rclone drops spaces at the ends of a password it reads from its input\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ptmx, tty, ioctl := openPTY(t)
			defer ptmx.Close()
			lflag := func() uint32 {
				var tio syscall.Termios
				ioctl(syscall.TCGETS, unsafe.Pointer(&tio))
				return tio.Lflag
			}
			// a menu turns echo off too, but also line mode
			atPassword := func() bool { return lflag()&(syscall.ECHO|syscall.ICANON) == syscall.ICANON }
			var typed strings.Builder // what the terminal echoes
			copied := make(chan struct{})
			go func() { _, _ = io.Copy(&typed, ptmx); close(copied) }()

			path, conf := loginBase(t, "#!/bin/sh\n[ \"$1\" = lsjson ] && exit 0\nexit 9\n")
			var gotStdin string
			launch := func(_, _, stdin string, _ ...string) error {
				gotStdin = stdin
				return os.WriteFile(conf, []byte(internxtConf), 0o600)
			}
			var out strings.Builder
			done := make(chan error, 1)
			go func() { done <- Run(tty, &out, path, launch) }()
			if _, err := ptmx.WriteString(toLogin + "\nme@example.com\n"); err != nil {
				t.Fatal(err)
			}
			for start := time.Now(); !atPassword(); time.Sleep(time.Millisecond) {
				if time.Since(start) > 5*time.Second {
					t.Fatal("echo is still on at the password prompt")
				}
			}
			if _, err := ptmx.WriteString(tt.pass + "\n" + tt.rest); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("Run() = %v\n%s", err, out.String())
			}
			if lflag()&(syscall.ECHO|syscall.ICANON) != syscall.ECHO|syscall.ICANON {
				t.Error("echo or line mode left off")
			}
			tty.Close()
			<-copied
			if strings.Contains(typed.String(), "hunter2") {
				t.Errorf("the terminal echoed the password: %q", typed.String())
			}
			if gotStdin != tt.wantStdin {
				t.Errorf("child stdin %q, want %q", gotStdin, tt.wantStdin)
			}
			if got := loginScreen(out.String()); got != tt.wantScreen {
				t.Errorf("screen:\n%s\nwant:\n%s", got, tt.wantScreen)
			}
		})
	}
}
