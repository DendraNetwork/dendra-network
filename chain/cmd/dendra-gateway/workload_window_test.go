package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpeningSurvivesOneBlockDuringSigning(t *testing.T) {
	dir := t.TempDir()
	g := deliveryGateway(t, dir)
	deliveryNetwork(t, g, dir, true)
	// The block after the quote closes while the signer runs.
	script := strings.Replace(deliveryCLI, `echo "$3" >> "$DENDRA_TEST_TX_LOG"`, `
   if [ "$3" = open-job ]; then
     case " $* " in *" --timeout-height 43 "*) ;; *) echo '{"txhash":"'"$A"'","code":30,"raw_log":"tx timeout height"}'; exit 0;; esac
   fi
   echo "$3" >> "$DENDRA_TEST_TX_LOG"`, 1)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "dendrad"), []byte(script), 0700))
	res := deliveryPost(t, g, workloadPath)
	require.Equal(t, 200, res.Code, res.Body.String())
	r := savedSettlementReceipt(t, dir)
	require.Equal(t, int64(43), r.OpenUntil)
	require.GreaterOrEqual(t, r.DebitUntil, r.OpenUntil)
}
