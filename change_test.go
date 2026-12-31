package main

import (
	"os"
	"testing"
	"time"
)

func TestAfter(t *testing.T) {
	f := t.TempDir() + "/runs"
	runs := func() int { b, _ := os.ReadFile(f); return len(b) }
	change := after(100*time.Millisecond, []string{"/bin/sh", "-c", "printf x >> " + f})
	for i := 0; i < 20; i++ { // longer than the quiet time, but never quiet
		change()
		time.Sleep(10 * time.Millisecond)
	}
	if n := runs(); n != 0 {
		t.Fatalf("%d runs while it is busy", n)
	}
	time.Sleep(500 * time.Millisecond)
	if n := runs(); n != 1 {
		t.Fatalf("%d runs, not 1", n)
	}
	change()
	time.Sleep(500 * time.Millisecond)
	if n := runs(); n != 2 {
		t.Fatalf("%d runs, not 2", n)
	}
}
