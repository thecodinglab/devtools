package platform

import (
	"errors"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// gioUnimap is GIO_UNIMAP of <linux/kd.h>: read the console's Unicode map.
const gioUnimap = 0x4B66

// unipair and unimapdesc are struct unipair and struct unimapdesc of
// <linux/kd.h>.
type unipair struct{ unicode, fontpos uint16 }

type unimapdesc struct {
	count   uint16
	entries *unipair
}

func consoleFont(f *os.File) (func(r rune) bool, error) {
	var pairs []unipair
	err := control(f, func(fd int) error {
		// The kernel answers ENOMEM when the map has more entries than
		// asked for, and says how many there are.
		for n := 1024; ; {
			buf := make([]unipair, n)
			d := unimapdesc{count: uint16(n), entries: &buf[0]}
			_, _, e := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), gioUnimap, uintptr(unsafe.Pointer(&d)))
			runtime.KeepAlive(buf)
			switch {
			case e == 0:
				pairs = buf[:min(int(d.count), n)]
				return nil
			case e == unix.ENOMEM && int(d.count) > n:
				n = int(d.count)
			default:
				return e
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if len(pairs) == 0 {
		return nil, errors.New("platform: the console font has no Unicode map")
	}
	set := make(map[rune]bool, len(pairs))
	for _, p := range pairs {
		set[rune(p.unicode)] = true
	}
	return func(r rune) bool { return set[r] }, nil
}
