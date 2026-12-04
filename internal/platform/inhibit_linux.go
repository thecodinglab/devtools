package platform

import "os/exec"

// inhibitArgv is systemd-inhibit taking a block lock on sleep (suspend and
// hibernate) for cat, which ends when its standard input closes. Only
// sleep: an idle lock would also keep the screen from locking.
func inhibitArgv(who, why string) ([]string, error) {
	inhibit, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		return nil, ErrNoInhibitor
	}
	cat, err := exec.LookPath("cat")
	if err != nil {
		return nil, ErrNoInhibitor
	}
	return []string{inhibit, "--what=sleep", "--mode=block", "--who=" + who, "--why=" + why, cat}, nil
}
