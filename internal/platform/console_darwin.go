package platform

import (
	"errors"
	"os"
)

func consoleFont(*os.File) (func(r rune) bool, error) {
	return nil, errors.New("platform: no Linux console on this system")
}
