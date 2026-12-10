package platform

import "os"

// physicalMemory reads MemTotal from /proc/meminfo, bounded (parseMeminfo).
func physicalMemory() (uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	return parseMeminfo(f)
}
