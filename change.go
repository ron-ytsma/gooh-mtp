package main

import (
	"log"
	"os/exec"
	"strings"
	"time"
)

// quiet is how long there must be no change, so a folder with a hundred songs gives one run and not a hundred.
const quiet = 2 * time.Second

// after gives a function to call at every change. The command runs when it is quiet again, never twice at the same time.
func after(quiet time.Duration, command []string) func() {
	c := make(chan struct{}, 1)
	go func() {
		for range c {
			for busy := true; busy; {
				select {
				case <-c:
				case <-time.After(quiet):
					busy = false
				}
			}
			if out, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
				log.Printf("on_change: %v: %v %s", command, err, strings.TrimSpace(string(out)))
			}
		}
	}()
	return func() {
		select {
		case c <- struct{}{}:
		default: // one is waiting already
		}
	}
}
