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
			ptmx, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
			if err != nil {
				t.Skip(err)
			}
			defer ptmx.Close()
			ioctl := func(req uint, arg unsafe.Pointer) {
				if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, ptmx.Fd(), uintptr(req), uintptr(arg)); e != 0 {
					t.Fatal(e)
				}
			}
			var n uint32
			ioctl(syscall.TIOCSPTLCK, unsafe.Pointer(&n)) // unlock the slave
			ioctl(syscall.TIOCGPTN, unsafe.Pointer(&n))
			// opened blocking, as a shell hands stdin over
			fd, err := syscall.Open("/dev/pts/"+strconv.Itoa(int(n)), syscall.O_RDWR|syscall.O_NOCTTY, 0)
			if err != nil {
				t.Fatal(err)
			}
			tty := os.NewFile(uintptr(fd), "tty")
			lflag := func() uint32 {
				var tio syscall.Termios
				ioctl(syscall.TCGETS, unsafe.Pointer(&tio)) // the master answers for the slave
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
