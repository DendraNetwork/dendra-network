package judgerole

import "fmt"

// Role is the judge role of a miner: on, off, or unread.
type Role string

const (
	// On seats the judge: the seat declares it, with its memory guard and its worker.
	On Role = "on"
	// Off is a reading that says no: the seat runs without the role and withdraws a declaration it reads.
	Off Role = "off"
	// Unread is no reading: no seat opens, nothing is declared or withdrawn, and the role is read again.
	Unread Role = "unread"
)

// Record is what this miner wrote the last time it decided its role (record.go), the counterpart of the kit's
// .env line DENDRA_MINER_JUDGE that join.sh reads: on holds a seat already taken, absent and off are a first seat.
// A record that exists and cannot be read is a fourth state, which join.sh's sed never had.
type Record string

const (
	RecordAbsent     Record = "absent"
	RecordOn         Record = "on"
	RecordOff        Record = "off"
	RecordUnreadable Record = "unreadable"
)

// Survey is the answer of the judge survey (deploy/hw_probe.sh --judge-survey, judge_mode).
type Survey string

const (
	SurveyResident   Survey = "resident"
	SurveyOnDemand   Survey = "on-demand"
	SurveyImpossible Survey = "impossible"
	SurveyUnknown    Survey = "unknown"
)

// Input is what the decision reads. A nil DiskGB or FloorGB is a figure that was not read. The Why fields say
// where each reading came from and are only copied into the answer.
type Input struct {
	Gate    Gate
	Record  Record
	DiskGB  *int64
	FloorGB *int64
	Survey  Survey

	GateWhy, DiskWhy, SurveyWhy string
}

// Decide is join.sh's sequence for a miner without --judge or --no-judge, on three readings and the record, with
// the one change that a missing reading is unread where join.sh gave JUDGE=0:
//
//  1. the default seat (join.sh, the block `if [ "$ROLE" = miner ] && [ "$JUDGE" != 1 ]`): a gate that is true
//     goes on, false is off, unknown is unread;
//  2. the disk floor (check_prereqs): a first seat (no record on) is off below the floor and unread on a disk or
//     a floor that was not read; a seat already taken is only warned about, and goes on;
//  3. the survey (judge_survey_apply): a first seat is off on impossible and unread on unknown; a seat already
//     taken is kept, on demand.
//
// The first step that does not let the seat through decides. A record that exists and cannot be read stands for
// neither a first seat nor a taken one: where the decision would depend on it, it is unread.
func Decide(in Input) (Role, string) {
	switch in.Gate {
	case GateTrue:
	case GateFalse:
		return Off, "the gate says this machine cannot judge: " + in.GateWhy
	default:
		return Unread, "the gate is not read: " + in.GateWhy
	}
	if in.DiskGB == nil || in.FloorGB == nil {
		missing := "the free disk where the judge model lands was not read: " + in.DiskWhy
		if in.FloorGB == nil {
			missing = "the judge's disk floor was not read: " + FloorEnv + " is not a whole number of GiB"
		}
		if r, why, decided := firstSeat(in.Record, Unread, missing); decided {
			return r, why
		}
	} else if *in.DiskGB < *in.FloorGB {
		if r, why, decided := firstSeat(in.Record, Off, fmt.Sprintf("the free disk, %d GiB, is below the judge floor of %d GiB (%s)", *in.DiskGB, *in.FloorGB, FloorEnv)); decided {
			return r, why
		}
	}
	switch in.Survey {
	case SurveyResident, SurveyOnDemand:
	case SurveyImpossible:
		if r, why, decided := firstSeat(in.Record, Off, "there is no room for the judge model as measured: "+in.SurveyWhy); decided {
			return r, why
		}
	default:
		if r, why, decided := firstSeat(in.Record, Unread, "the memory survey was not read: "+in.SurveyWhy); decided {
			return r, why
		}
	}
	return On, "the gate is true, the disk and the memory survey let the seat through"
}

// firstSeat applies a refusal of the disk floor or of the survey: a taken seat (record on) is not decided (the
// step lets it through), a first seat takes the answer the refusal gives (off for a reading, unread for a missing
// one), and a record that cannot be read leaves the role unread.
func firstSeat(rec Record, answer Role, why string) (Role, string, bool) {
	switch rec {
	case RecordOn:
		return "", "", false
	case RecordAbsent, RecordOff:
		return answer, why, true
	}
	return Unread, "the record of the last decided role is unreadable and the decision depends on it (" + why + ")", true
}
