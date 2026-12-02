package main

// The kit floor, read in one place.
//
// The relay reads DENDRA_KIT_MIN and DENDRA_KIT_DEADLINE through these functions, so a value the
// relay accepts is the value every other reader accepts, and the deadline is compared the same way
// everywhere. The forms are the ones the network publication checks before it publishes:
//   DENDRA_KIT_MIN       a kit number: ASCII digits, no leading zero, at most nine of them
//                        (1 to 999999999). A floor of 0 is refused, since it would refuse nothing
//                        beyond a body without the field.
//   DENDRA_KIT_DEADLINE  a UTC instant YYYY-MM-DDThh:mm:ssZ, two digits in every field but the year,
//                        one that exists on the calendar.
// Whitespace around a value is ignored. Anything else is an error, never a default. The floor
// applies from the deadline on, the deadline itself included.

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	kitMinEnv      = "DENDRA_KIT_MIN"
	kitDeadlineEnv = "DENDRA_KIT_DEADLINE"
	// The layout every deadline must carry, the Z included: it is what makes the instant UTC.
	kitDeadlineLayout = "2006-01-02T15:04:05Z"
)

var (
	kitMinForm      = regexp.MustCompile(`^[1-9][0-9]{0,8}$`)
	kitDeadlineForm = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$`)
)

// stripEnvText trims the surrounding whitespace of a raw value. An unset or empty value reads as
// unset, so a variable set to blanks is the same as an absent one.
func stripEnvText(raw string) string {
	return strings.TrimSpace(raw)
}

// parseKitMin returns the floor a raw string names: 0 when unset (the caller treats 0 as "no
// floor", the same None the reference uses), or an error for anything past the kit-number form.
func parseKitMin(raw string) (int64, error) {
	s := stripEnvText(raw)
	if s == "" {
		return 0, nil
	}
	if !kitMinForm.MatchString(s) {
		return 0, fmt.Errorf("%s=%q is not a kit number (a positive integer of at most nine ASCII digits, no leading zero)", kitMinEnv, raw)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a kit number (a positive integer of at most nine ASCII digits, no leading zero)", kitMinEnv, raw)
	}
	return n, nil
}

// parseKitDeadline returns the deadline a raw string names, as UTC seconds: 0 when unset, or an
// error for anything that is not an instant YYYY-MM-DDThh:mm:ssZ which exists. The form is checked
// first, since the parser alone would read one-digit fields the publication refuses.
func parseKitDeadline(raw string) (float64, error) {
	s := stripEnvText(raw)
	if s == "" {
		return 0, nil
	}
	if !kitDeadlineForm.MatchString(s) {
		return 0, fmt.Errorf("%s=%q does not read YYYY-MM-DDThh:mm:ssZ in UTC", kitDeadlineEnv, raw)
	}
	when, err := time.Parse(kitDeadlineLayout, s)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not an instant that exists", kitDeadlineEnv, raw)
	}
	return float64(when.Unix()), nil
}

// kitPolicy is the parsed pair of the two variables. Floor 0 and deadline 0 together mean dormant;
// a floor with no deadline, or the reverse, is an error the service refuses to start on, since a
// half-configured refusal that stayed dormant would be read as armed by whoever deployed it.
type kitPolicy struct {
	floor      int64
	deadlineTS float64
	err        string
}

// kitPolicyFromEnv returns (floor, deadline, error) from the two raw values. Both unset: dormant,
// with no error. Both set and well formed: armed from the deadline instant. Anything else: a
// configuration error, and the caller refuses to start rather than guess a floor or a date.
func kitPolicyFromEnv(minRaw, deadlineRaw string) kitPolicy {
	m := stripEnvText(minRaw)
	d := stripEnvText(deadlineRaw)
	if m == "" && d == "" {
		return kitPolicy{}
	}
	if m == "" || d == "" {
		return kitPolicy{err: fmt.Sprintf("%s and %s are set together or not at all (KIT_MIN=%q, KIT_DEADLINE=%q)",
			kitMinEnv, kitDeadlineEnv, minRaw, deadlineRaw)}
	}
	floor, err := parseKitMin(m)
	if err != nil {
		return kitPolicy{err: err.Error()}
	}
	deadline, err := parseKitDeadline(d)
	if err != nil {
		return kitPolicy{err: err.Error()}
	}
	return kitPolicy{floor: floor, deadlineTS: deadline}
}

// floorInForce is the floor a kit is held to at now (UTC seconds): 0 while the policy is dormant
// or before the deadline, the floor from the deadline on, the deadline itself included. A floor
// without a deadline, or the reverse, is refused rather than read as dormant.
func floorInForce(floor int64, deadlineTS float64, now float64) (int64, error) {
	if floor == 0 && deadlineTS == 0 {
		return 0, nil
	}
	if floor == 0 || deadlineTS == 0 {
		return 0, fmt.Errorf("kit floor %v and deadline %v: one without the other is not a policy", floor, deadlineTS)
	}
	if now >= deadlineTS {
		return floor, nil
	}
	return 0, nil
}
