package store

import (
	"os"
	"testing"

	"devtools/internal/testkit"
)

// The test binary is also the helper programs below when testkit's
// variable names one.
func TestMain(m *testing.M) {
	testkit.RegisterHelper(helperFullVolume, runFullVolume)
	testkit.RunHelper()
	os.Exit(m.Run())
}
