package presence

import (
	"time"
)

func resetCommitKit() {
	commitKit.Lock()
	defer commitKit.Unlock()
	commitKit.cli, commitKit.jobs, commitKit.jobsAt, commitKit.jobsRead = KitCLI{}, 0, time.Time{}, false
	commitKit.confirmedAt = time.Time{}
	commitKit.jobsWait, commitKit.cache, commitKit.log = 0, EpochCache{}, nil
}
