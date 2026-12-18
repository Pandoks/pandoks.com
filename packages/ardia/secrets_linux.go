package main

import (
	"log"

	"golang.org/x/sys/unix"
)

func init() {
	// Keep same-UID browser processes out of the service's memory and /proc environment.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		log.Fatal(err)
	}
}
