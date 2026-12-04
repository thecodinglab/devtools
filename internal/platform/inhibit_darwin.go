package platform

import "os/exec"

// inhibitArgv is caffeinate -i, which keeps the system from idle sleep
// while cat runs and lets the display sleep; cat ends when its standard
// input closes. caffeinate names no holder or reason of its own.
func inhibitArgv(who, why string) ([]string, error) {
	caffeinate, err := exec.LookPath("caffeinate")
	if err != nil {
		caffeinate = "/usr/bin/caffeinate"
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		cat = "/bin/cat"
	}
	return []string{caffeinate, "-i", cat}, nil
}
