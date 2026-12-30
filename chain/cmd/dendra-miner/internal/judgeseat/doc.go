// Package judgeseat manages the judge declaration, memory guard and drain signal for one identity.
package judgeseat

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/presence"
	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/wire"
)

// Runner runs one CLI call and keeps its exit code apart.
type Runner func(args ...string) presence.Answer

func firstLine(text string, limit int) string {
	for _, ln := range strings.Split(text, "\n") {
		if s := strings.TrimSpace(ln); s != "" {
			r := []rune(s)
			if len(r) > limit {
				r = r[:limit]
			}
			return string(r)
		}
	}
	return ""
}

func failed(what string, a presence.Answer) string {
	why := firstLine(a.Err, 200)
	if why == "" {
		why = firstLine(a.Out, 200)
	}
	if why == "" {
		code := "unknown"
		if a.Ran {
			code = strconv.Itoa(a.Code)
		}
		why = "exit " + code
	}
	return fmt.Sprintf("`%s` failed (%s)", what, why)
}

// jsonObject returns the JSON object the text holds as a whole, or nil.
func jsonObject(text string) wire.Object {
	d, err := wire.Parse([]byte(strings.TrimSpace(text)))
	if err != nil {
		return nil
	}
	return d
}
