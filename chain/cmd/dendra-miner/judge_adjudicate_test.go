package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/DendraNetwork/dendra-network/chain/cmd/dendra-miner/internal/chaincli"
)

func TestAdjudicationBroadcastLog(t *testing.T) {
	const secret = "sk-live-FakeToken0123456789abcdef"
	const passphrase = "bench passphrase"
	for _, tc := range []struct {
		name, script, state, detail string
	}{
		{
			name:   "process failure",
			script: "printf 'runtime/cgo: pthread_create failed: Resource temporarily unavailable\\n' >&2; exit 2",
			detail: "exit status 2: pthread_create failed: Resource temporarily unavailable",
		},
		{
			name:   "unreadable successful response",
			script: "printf 'garbage'; printf 'connection refused\\n' >&2; exit 0",
			detail: "broadcast unreadable",
		},
		{
			name: "credentials and control characters",
			script: fmt.Sprintf("printf '%%s\\n' 'stdout must stay out of the log'; "+
				"printf '\\033[31mconnection refused: Authorization: Bearer %%s\\r\\n' '%s' >&2; "+
				"printf 'passphrase=%%s\\n' '%s' >&2; exit 2", secret, passphrase),
			detail: "exit status 2: connection refused",
		},
		{
			name:   "unrecognized stderr",
			script: "printf '%s\\n' '" + strings.Repeat("unrecognized ", 25) + secret + "' >&2; exit 2",
			detail: "exit status 2: stderr details withheld",
		},
		{
			name: "structured stderr",
			script: fmt.Sprintf("printf '%%s\\n' '{\"txhash\":\"%s\",\"code\":2,\"raw_log\":\"%s\"}' >&2; exit 2",
				strings.Repeat("ab", 32), secret),
			state:  "failed",
			detail: "exit status 2: stderr details withheld",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chaincli.Use(nil)
			fakeCLI(t, tc.script)
			t.Setenv(chaincli.GasPriceEnv, "0.0025udndr")
			w := judgeWorker{chain: chain{chaincli.Chain{
				ID: "v102-txretry", ChainID: "dendra", Backend: "test", Pass: passphrase,
			}}}
			w.options.adjudicate = true
			o := sealedObservation(0, 9)
			o.audit.redoSettled, o.audit.redoVector = true, true

			logFile, err := os.CreateTemp(t.TempDir(), "judge-log")
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			old := os.Stdout
			os.Stdout = logFile
			defer func() { os.Stdout = old }()
			open, waits := w.redoStep(o)
			os.Stdout = old
			if !open || !waits || o.audit.redoAdjudicated {
				t.Fatal("an unconfirmed adjudication must still be retried")
			}
			if _, err := logFile.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(logFile)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(got), secret) || strings.Contains(string(got), passphrase) {
				t.Fatal("the adjudication log exposed credentials")
			}
			state := tc.state
			if state == "" {
				state = "unconfirmed"
			}
			want := "[judge] v102-txretry adjudicate-dispute job1: " + state + " " + tc.detail + "\n"
			if string(got) != want {
				t.Fatalf("adjudication log = %q, want %q", got, want)
			}
		})
	}
}
