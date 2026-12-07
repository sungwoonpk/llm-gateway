//go:build unix

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// reloadSignal sends on requests each time the process gets SIGHUP, which is how an operator asks a running gateway to
// read its configuration again (`kill -HUP <pid>`). The returned function stops listening.
func reloadSignal(requests chan<- struct{}) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
				select {
				case requests <- struct{}{}:
				default: // a reload is already waiting, and it will read the file after this signal anyway
				}
			case <-done:
				return
			}
		}
	}()
	return func() { signal.Stop(ch); close(done) }
}
