package runusage

import (
	"os"
	"testing"

	"github.com/stump-wtf/harness/internal/ledger"
)

// TestMain turns off the run ledger's fdatasync for this binary: the tests
// fold usage into a real ledger with synced appends, and none of them tests
// durability. On a loaded shared runner a sync ran past the ledger's 2s
// SyncTimeout and failed TestFoldStreamFillsTheTranscriptHole (actions run
// 24920). See ledger.SkipSyncForTesting.
func TestMain(m *testing.M) {
	ledger.SkipSyncForTesting()
	os.Exit(m.Run())
}
