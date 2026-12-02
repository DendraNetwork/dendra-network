package capacity

import (
	"net/url"
	"strconv"
)

// BenchTarget says whether raw may receive the reports in place of the registry (capacity_cli.go's --post-to,
// for the equivalence bench): plain http to 127.0.0.1 itself, on a numbered port, with nothing else in the
// authority. A prefix test let http://127.0.0.1:@elsewhere.example/ through, whose host is elsewhere: what
// precedes the "@" is user information.
func BenchTarget(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Hostname() != "127.0.0.1" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	return err == nil && port > 0 && port <= 65535 && u.Host == "127.0.0.1:"+u.Port()
}
