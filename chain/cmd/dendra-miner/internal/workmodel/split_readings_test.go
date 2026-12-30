package workmodel

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestSplitBudgetRejectsInvalidReadings(t *testing.T) {
	const card = "GPU-11111111-2222-3333-4444-555555555555 "
	const row = card + "50000 40000\n"
	var many strings.Builder
	for i := range 65 {
		fmt.Fprintf(&many, "GPU-11111111-2222-3333-4444-%012d 50000 40000\n", i)
	}
	for _, tc := range []struct{ input, why string }{
		{row + row, "duplicate card reading"},
		{card + "50000 50001", "invalid available memory"},
		{card + "? 0", "invalid available memory"},
		{many.String(), "invalid card reading"},
		{strings.Repeat(" ", 16385), "card readings could not be read within their size limit"},
	} {
		dir := t.TempDir()
		_, err := UpdateBudget(dir, strings.NewReader(tc.input), true, time.Unix(1728000000, 0), "")
		if err == nil || err.Error() != tc.why {
			t.Fatalf("want %q, got %v", tc.why, err)
		}
		if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
			t.Fatal(files, err)
		}
	}
}
