package boot

import (
	"os"

	"devtools/internal/platform"
	"devtools/internal/server"
)

// envInhibit turns the hold on the machine's sleep off with 0 (default
// on); the tests' servers set it, so that their agents do not keep the
// machine of the developer awake.
const envInhibit = "DEVTOOLS_INHIBIT_SLEEP"

// sleepOptions lets the server keep this machine from sleeping while an
// agent of its panes works (server/sleep.go).
func sleepOptions(o *server.Options) {
	if os.Getenv(envInhibit) == "0" {
		return
	}
	o.InhibitSleep = inhibitSleep
}

func inhibitSleep(who, why string) (server.SleepHold, error) {
	in, err := platform.InhibitSleep(who, why)
	if err != nil {
		return nil, err
	}
	return in, nil
}
