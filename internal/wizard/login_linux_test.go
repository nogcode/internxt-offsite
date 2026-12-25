package wizard

import (
	"fmt"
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

func TestPickOnATerminalShorterThanTheMenu(t *testing.T) {
	rows := make([]string, 20)
	for i := range rows {
		rows[i] = fmt.Sprintf("row %d", i)
	}
	for typed, want := range map[string]int{
		strings.Repeat("j", 7) + "kk\r": 5,
		"k\r":                           19, // wraps to the last row
	} {
		ptmx, tty, ioctl := openPTY(t)
		ioctl(syscall.TIOCSWINSZ, unsafe.Pointer(&[4]uint16{8, 40})) // 5 of the 20 rows fit
		if _, err := ptmx.WriteString(typed); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		if got := newWiz(tty, &out).pick("title", rows, 0); got != want {
			t.Errorf("%q chose row %d, want %d", typed, got, want)
		}
		if s := out.String(); !strings.HasPrefix(s[strings.LastIndex(s, "› "):], "› "+rows[want]+"\r") {
			t.Errorf("%q: the cursor is not on row %d, the one chosen:\n%q", typed, want, s)
		}
		_ = tty.Close()
		_ = ptmx.Close()
	}
}

func TestPasswordIsNotEchoedOnATerminal(t *testing.T) {
	ptmx, tty, ioctl := openPTY(t)
	defer ptmx.Close()
	echo := func() bool {
		var tio syscall.Termios
		ioctl(syscall.TCGETS, unsafe.Pointer(&tio))
		return tio.Lflag&syscall.ECHO != 0
	}
	var echoed strings.Builder
	copied := make(chan struct{})
	go func() { _, _ = io.Copy(&echoed, ptmx); close(copied) }()

	var out strings.Builder
	w, conf := loginWiz(t, tty, &out, "#!/bin/sh\nexit 0\n")
	var stdin string
	w.launch = func(_, _, in string, _ ...string) error {
		stdin = in
		return os.WriteFile(conf, []byte(internxtConf), 0o600)
	}
	done := make(chan bool, 1)
	go func() { done <- w.login() }()
	if _, err := ptmx.WriteString("me@example.com\n"); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); echo(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("echo is still on at the password prompt")
		}
	}
	if _, err := ptmx.WriteString("hunter2\n123456\n"); err != nil {
		t.Fatal(err)
	}
	if !<-done {
		t.Fatalf("login failed:\n%s", out.String())
	}
	if !echo() {
		t.Error("echo left off")
	}
	_ = tty.Close()
	<-copied
	if strings.Contains(echoed.String()+out.String(), "hunter2") {
		t.Errorf("the password was shown: %q\n%s", echoed.String(), out.String())
	}
	if want := lines("me@example.com", "y", "hunter2", "hunter2", "n", "123456"); stdin != want {
		t.Errorf("rclone's stdin %q, want %q", stdin, want)
	}
}
