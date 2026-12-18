package main

import (
	"errors"
	"os"
)

func main() {
	os.Exit(exitCode(rootCmd.Execute()))
}

// exitCode separates "ran correctly but produced no plan" from a failure, so a
// script can tell them apart.
func exitCode(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errNoPlan):
		return 2
	}
	return 1
}
