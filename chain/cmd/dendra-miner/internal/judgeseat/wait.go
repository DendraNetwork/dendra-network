package judgeseat

import (
	"fmt"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/hostcmd"
	"time"
)

// The bounds of the wait for the judge model (docker/entrypoint-services.sh, the judge role): 30 minutes
// (19 GB over an ordinary link), a reading every 10 s, the progress said every 2 minutes.
const (
	WaitBound    = 1800
	WaitStep     = 10
	WaitProgress = 120
)

// WaitOutcome is how the wait ended: the model found, the daemon still running, and the seconds counted.
type WaitOutcome struct {
	Found, Live bool
	Waited      int
}

// WaitModel is the wait of docker/entrypoint-services.sh before judge_worker.py starts: the juror must not
// start before its model exists on the judge engine, since `judge-model-init` pulls it in the background
// while the key is there within seconds. alive is the daemon (`kill -0 "$MPID"`): a wait it ends is neither
// a model found nor a timeout, and the judge then does not start. The judge starts when the daemon lives,
// found or not: until the model is there it abstains on its sealed seats, which the lines say. The shell keeps the
// words of the Python worker, which leaves such a seat mute.
//
// The engine's model list must name the model (EngineLists, the reading the judge itself trusts), where the
// shell probe searched the model's name in the raw text of /api/tags: a named difference of the bench.
func WaitModel(endpoint, model, id string, alive func() bool, sleep func(time.Duration), log func(string)) WaitOutcome {
	shown, missing := model, model
	if model == "" {
		shown, missing = "(unnamed)", "?"
	}
	jw, ok := 0, false
	for jw < WaitBound {
		if !alive() {
			break
		}
		if listed, err := EngineLists(endpoint, model); err == nil && listed {
			ok = true
			break
		}
		if jw%WaitProgress == 0 {
			log(fmt.Sprintf("[judge] waiting for judge model %s on %s — ~19 GB to download, %ds elapsed", shown, endpoint, jw))
		}
		jw += WaitStep
		sleep(WaitStep * time.Second)
	}
	live := alive()
	switch {
	case ok && live:
		log(fmt.Sprintf("[judge] judge model available on %s after %ds", endpoint, jw))
		log(fmt.Sprintf("[judge] key %s ready -> judge_worker (committee role; judge Ollama=%s)", id, endpoint))
	case live:
		log(fmt.Sprintf("[judge] WARNING: judge model %s not found on %s after 30 min.", missing, endpoint))
		log(fmt.Sprintf("[judge] The worker starts anyway, but it cannot judge without its model: it abstains on its sealed seats near their deadline until the model is on %s (judge-model-init retries a failed pull).", endpoint))
		log("[judge] Check: " + hostcmd.Logs("judge-model-init") + "  (pull failed? disk full? tag missing?)")
		log(fmt.Sprintf("[judge] judge_worker started without its model (committee role; judge Ollama=%s): it abstains on its sealed seats until the model is there", endpoint))
	default:
		log(fmt.Sprintf("[judge] the miner daemon stopped during the wait for the judge model (%ds): judge_worker is not started, and the container stops with the daemon", jw))
	}
	return WaitOutcome{Found: ok, Live: live, Waited: jw}
}
