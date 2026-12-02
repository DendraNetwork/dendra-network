package main

import (
	"fmt"
	"strings"
)

// Reading of the public-exposure flags and the listen addresses, one definition for the gateway.
// A flag that drives a security guard is read here and nowhere else, so every guard of this
// command answers the same question the same way.
//
// The vocabulary is closed: 1/true/yes/on arm, 0/false/no/off and the empty string do not, and
// case and surrounding whitespace do not matter. A value outside the vocabulary is never
// interpreted: the caller refuses to start, because a typo that fell back to the permissive
// default would expose the gateway with its guards disarmed.
var (
	flagArmed = []string{"1", "true", "yes", "on"}
	flagInert = []string{"0", "false", "no", "off", ""}
	// Listen addresses confined to the local machine. The empty string is deliberately absent.
	loopbackHosts = []string{"127.0.0.1", "localhost", "::1", "[::1]"}
)

// errInvalidFlag reports a security flag whose value has no meaning. The process refuses to
// start on it.
type errInvalidFlag struct {
	name  string
	value string
}

func (e *errInvalidFlag) Error() string {
	return fmt.Sprintf("%s=%q: unrecognised value. Set %s to arm, %s or nothing otherwise. "+
		"A security guard does not guess the intent behind an unknown value.",
		e.name, e.value, strings.Join(flagArmed, "/"), strings.Join(withoutEmpty(flagInert), "/"))
}

func withoutEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// securityFlag returns the armed state of one security flag, or an error on a value outside the
// vocabulary. Absent and empty are the two ways of not setting the variable and read identically.
func securityFlag(value, name string) (bool, error) {
	raw := strings.ToLower(strings.TrimSpace(value))
	for _, v := range flagArmed {
		if raw == v {
			return true, nil
		}
	}
	for _, v := range flagInert {
		if raw == v {
			return false, nil
		}
	}
	return false, &errInvalidFlag{name: name, value: value}
}

// listensLocally says whether the listen address is confined to the local machine. An empty
// address is a network listen (bind("") means all interfaces), so classifying it as loopback
// would silence every guard that depends on this address.
func listensLocally(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	for _, v := range loopbackHosts {
		if h == v {
			return true
		}
	}
	return false
}
