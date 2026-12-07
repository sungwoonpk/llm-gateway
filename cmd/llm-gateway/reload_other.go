//go:build !unix

package main

// reloadSignal does nothing where there is no SIGHUP (Windows): the configuration is read when the gateway starts.
func reloadSignal(chan<- struct{}) (stop func()) { return func() {} }
