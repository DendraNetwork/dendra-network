//go:build !linux

package wallet

// echoOff changes nothing outside Linux: there the echo goes off in term.ReadPassword, as before.
func echoOff(int) (func(), error) { return func() {}, nil }
