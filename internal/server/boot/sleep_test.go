package boot

import (
	"testing"

	"devtools/internal/server"
)

func TestSleepOptionsOnUnlessTurnedOff(t *testing.T) {
	t.Setenv(envInhibit, "")
	var o server.Options
	sleepOptions(&o)
	if o.InhibitSleep == nil {
		t.Fatal("the hold on the machine's sleep is off by default")
	}
	t.Setenv(envInhibit, "0")
	o = server.Options{}
	sleepOptions(&o)
	if o.InhibitSleep != nil {
		t.Fatalf("%s=0 does not turn it off", envInhibit)
	}
}
