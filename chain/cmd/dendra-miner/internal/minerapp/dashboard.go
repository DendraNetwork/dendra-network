//go:build linux

package minerapp

import (
	"strconv"
	"time"
)

// The dashboard of the status page: one card per subject, one sentence each, the level written as a word as well as
// coloured. A card says what was read. A value the page did not read is "Not read", never a pass: a card is green only
// for a reading that was made and is fine.

const (
	levelOK     = "ok"
	levelWarn   = "warn"
	levelBad    = "bad"
	levelUnread = "unread"
)

var levelWords = map[string]string{levelOK: "Fine", levelWarn: "Needs attention", levelBad: "Problem", levelUnread: "Not read"}

type card struct{ Title, Level, Word, Text string }

func newCard(title, level, text string) card {
	return card{Title: title, Level: level, Word: levelWords[level], Text: text}
}

// dashInput is what the cards read: strings and numbers already taken from the miner's own documents.
type dashInput struct {
	Now          time.Time
	Container    string // docker state of the miner container; "" when the miner could not be verified
	WrittenAt    time.Time
	Registration string // the miner's registration state; "" when not read
	OwnerWait    bool
	Presence     string // "proven", or what the presence check said; "" when not read
	PresenceAt   int64  // unix seconds
	HourlyRC     string // "0", "1" or "2"; "" when not read
	HourlyAt     int64
	HourlyKO     string
	Judge        string // the judge setting: "on", "off", "auto"; "" when not read
	JudgeSeat    string // "true", "false" or ""
	Update       string // the result recorded by the updater; "" when none
	Offered      int    // the cards that wait for the owner's yes to a miner of their own
}

// dashboardCards turns the readings into the cards. The thresholds are the ones the page's other rows already use:
// the status document is current within 90 seconds, presence within an hour, the hourly diagnostic within two hours.
func dashboardCards(in dashInput) []card {
	var cards []card

	switch in.Container {
	case "running":
		cards = append(cards, newCard("Miner container", levelOK, "Running."))
	case "":
		cards = append(cards, newCard("Miner container", levelUnread, "The container could not be verified. Check Docker."))
	default:
		cards = append(cards, newCard("Miner container", levelBad, "Not running (docker reports "+in.Container+"). The miner earns nothing while it is down."))
	}

	switch {
	case in.WrittenAt.IsZero():
		cards = append(cards, newCard("Status report", levelUnread, "The miner has written no status report this page can read."))
	case in.Now.Sub(in.WrittenAt) < -time.Minute:
		cards = append(cards, newCard("Status report", levelWarn, "Its time is ahead of this machine's clock. Check the clocks."))
	case in.Now.Sub(in.WrittenAt) > 90*time.Second:
		cards = append(cards, newCard("Status report", levelWarn, "Stale: the miner has not written it for over 90 seconds."))
	default:
		cards = append(cards, newCard("Status report", levelOK, "Written within the last 90 seconds."))
	}

	switch {
	case in.OwnerWait:
		cards = append(cards, newCard("Registration", levelWarn, "Waiting for the owner wallet to sign the registration."))
	case in.Registration == "registered":
		cards = append(cards, newCard("Registration", levelOK, "Registered on the chain."))
	case in.Registration == "":
		cards = append(cards, newCard("Registration", levelUnread, "The registration state was not read."))
	default:
		cards = append(cards, newCard("Registration", levelWarn, "State: "+in.Registration+"."))
	}

	switch {
	case in.Presence == "":
		cards = append(cards, newCard("Presence", levelUnread, "No presence check was read."))
	case in.Presence != "proven":
		cards = append(cards, newCard("Presence", levelWarn, "The last check said: "+in.Presence+"."))
	case in.PresenceAt > in.Now.Add(time.Minute).Unix():
		cards = append(cards, newCard("Presence", levelWarn, "The proof is dated in the future. Check the rig clock."))
	case in.PresenceAt <= 0 || in.Now.Sub(time.Unix(in.PresenceAt, 0)) > time.Hour:
		cards = append(cards, newCard("Presence", levelWarn, "Proven, but not checked within the last hour."))
	default:
		cards = append(cards, newCard("Presence", levelOK, "Proven within the last hour."))
	}

	switch in.HourlyRC {
	case "0":
		if in.HourlyAt > in.Now.Add(time.Minute).Unix() {
			cards = append(cards, newCard("Hourly diagnostic", levelWarn, "The report is dated in the future. Check the rig clock."))
		} else if in.HourlyAt <= 0 || in.Now.Sub(time.Unix(in.HourlyAt, 0)) > 2*time.Hour {
			cards = append(cards, newCard("Hourly diagnostic", levelWarn, "Healthy, but not run within the last two hours."))
		} else {
			cards = append(cards, newCard("Hourly diagnostic", levelOK, "Every check passed."))
		}
	case "1":
		text := "At least one check failed."
		if n, err := strconv.ParseUint(in.HourlyKO, 10, 64); err == nil && n > 0 {
			text = plural(n, "check") + " failed. The list is under Hourly diagnostic."
		}
		cards = append(cards, newCard("Hourly diagnostic", levelBad, text))
	case "2":
		cards = append(cards, newCard("Hourly diagnostic", levelWarn, "Some checks could not be measured."))
	default:
		cards = append(cards, newCard("Hourly diagnostic", levelUnread, "No hourly diagnostic was read."))
	}

	switch {
	case in.Judge == "":
		cards = append(cards, newCard("Judge", levelUnread, "The judge setting was not read."))
	case in.Judge == "off":
		cards = append(cards, newCard("Judge", levelOK, "Off: this identity mines and does not judge."))
	case in.JudgeSeat == "true":
		cards = append(cards, newCard("Judge", levelOK, "On, and its seat is declared on the chain."))
	case in.JudgeSeat == "false":
		cards = append(cards, newCard("Judge", levelWarn, "On, but no seat is declared on the chain yet."))
	default:
		cards = append(cards, newCard("Judge", levelUnread, "On; the seat declaration was not read."))
	}

	if in.Offered > 0 {
		more := "One more card is supported and can have a miner of its own. It waits for your yes"
		if in.Offered > 1 {
			more = strconv.Itoa(in.Offered) + " more cards are supported and can have a miner each. They wait for your yes"
		}
		cards = append(cards, newCard("Other cards", levelWarn, more+", because a miner locks a stake. The free memory and disk decide how many start. The Updates page says how much each one locks and gives the command."))
	}

	switch in.Update {
	case "overdue", "stuck":
		cards = append(cards, newCard("Kit updates", levelBad, updateWarning(in.Update)))
	case "waiting":
		cards = append(cards, newCard("Kit updates", levelBad, updateWarning("failed")))
	case "available":
		cards = append(cards, newCard("Kit updates", levelWarn, "A newer release is out. Select it in the flight sheet of this rig."))
	case "current", "updated", "checked":
		cards = append(cards, newCard("Kit updates", levelOK, "Up to date or updated; see the Updates page."))
	case "none":
		cards = append(cards, newCard("Kit updates", levelOK, "No update has been recorded yet."))
	case "skipped":
		cards = append(cards, newCard("Kit updates", levelWarn, "The last update was skipped."))
	case "failed", "refused":
		cards = append(cards, newCard("Kit updates", levelBad, "The last update did not install. See the Updates page."))
	case "unmeasured":
		cards = append(cards, newCard("Kit updates", levelWarn, "The update check was incomplete."))
	default:
		cards = append(cards, newCard("Kit updates", levelUnread, "No update result was read."))
	}
	return cards
}
