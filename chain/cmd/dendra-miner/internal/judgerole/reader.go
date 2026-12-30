package judgerole

// ModelsDirEnv identifies the volume holding the judge model.
const ModelsDirEnv = "DENDRA_JUDGE_MODELS_DIR"

// Result is one reading of the role.
type Result struct {
	Role    Role
	Why     string
	Gate    Gate
	GateWhy string
}

type Reader struct {
	Root   string
	Getenv func(string) string
	// RecordPath is the record of the last decided role (RecordPath).
	RecordPath string
	// Engine is the judge engine guard (EngineAnswers on the judge engine's endpoint); nil asks nothing.
	Engine func() (bool, string)
}

// Read decides the role now. A role decided on is unread when the judge engine does not answer: the kit has that
// engine only while its judge profile runs, and a seat taken without it would declare a judge that cannot answer.
func (r *Reader) Read() Result {
	root := r.Root
	if root == "" {
		root = "/"
	}
	getenv := r.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if err := CheckRAMFloor(getenv); err != nil {
		return Result{Role: Unread, Why: err.Error(), Gate: GateUnknown, GateWhy: err.Error()}
	}
	gate, gateWhy := ReadGate(MemTotalMB(root), getenv)
	rec, recWhy := ReadRecord(r.RecordPath)
	disk, diskWhy := DiskGB(root, getenv(ModelsDirEnv))
	survey, surveyWhy := ReadSurvey(root, minRAMMB(getenv))
	role, why := Decide(Input{Gate: gate, Record: rec, DiskGB: disk, FloorGB: FloorGB(getenv), Survey: survey,
		GateWhy: gateWhy, DiskWhy: diskWhy, SurveyWhy: surveyWhy})
	if rec == RecordUnreadable && role == Unread {
		why += "; " + recWhy
	}
	if role == On && r.Engine != nil {
		if up, engineWhy := r.Engine(); !up {
			role, why = Unread, "the role reads on, but "+engineWhy+": no seat is taken until the judge engine answers"
		}
	}
	return Result{Role: role, Why: why, Gate: gate, GateWhy: gateWhy}
}
