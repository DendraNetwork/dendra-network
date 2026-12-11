package pseudonym

import "time"

// nowFunc is the wall clock in whole seconds; a test replaces it.
var nowFunc = func() int64 { return time.Now().Unix() }
