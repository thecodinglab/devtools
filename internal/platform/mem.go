package platform

import (
	"bufio"
	"errors"
	"io"
	"strconv"
	"strings"
)

// PhysicalMemory returns the physical memory of the machine in bytes:
// hw.memsize on macOS, the MemTotal line of /proc/meminfo on Linux (the
// memory the kernel manages, a little less than what is installed). The
// per-machine limit of spawned conversations of devtools ai is derived from
// it (section 9 of docs/ai-plan.md: one per GiB). It is never 0 without an
// error.
func PhysicalMemory() (uint64, error) {
	n, err := physicalMemory()
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, errors.New("platform: the system reports no physical memory")
	}
	return n, nil
}

// maxMeminfo bounds what parseMeminfo reads of /proc/meminfo: the file is
// about 1.5 KiB with some fifty lines, and MemTotal is its first line, so
// 64 KiB is far more than any kernel writes.
const maxMeminfo = 64 << 10

// parseMeminfo reads the MemTotal line of a /proc/meminfo, at most
// maxMeminfo bytes of it, and returns its value in bytes. The kernel
// writes the line as "MemTotal:       16318412 kB", the unit always kB,
// which means KiB; a line in another unit, a value that does not fit in
// 64 bits once multiplied, or no MemTotal line at all is an error.
func parseMeminfo(r io.Reader) (uint64, error) {
	sc := bufio.NewScanner(io.LimitReader(r, maxMeminfo))
	for sc.Scan() {
		rest, ok := strings.CutPrefix(sc.Text(), "MemTotal:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) != 2 || fields[1] != "kB" {
			return 0, errors.New("platform: malformed MemTotal line in /proc/meminfo")
		}
		kib, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil || kib > 1<<54 {
			return 0, errors.New("platform: malformed MemTotal value in /proc/meminfo")
		}
		return kib << 10, nil
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return 0, errors.New("platform: no MemTotal line in /proc/meminfo")
}
