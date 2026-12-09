package controller

import (
	"testing"
	"time"
)

// TestWarningConfigCleanupBudget pins the shipped warning budget values
// (decision, 10 Dec 2026; see docs/BUILD-NOTES.md). Cleanup stays 3s:
// the slowest measured cleanup is 2.057s and the 8s figure from the
// node-wide API stall was never a measured cleanup duration. The predict
// package pins the bands this budget produces (TestShippedCleanupBudget)
// through its mirror of this config; this test pins the config itself,
// so editing the value here without updating the mirror fails loudly
// instead of silently moving the live bands. Buffer and the decision
// margin are pinned too: the decision puts stall risk in that 20s of
// slack, not in Cleanup.
func TestWarningConfigCleanupBudget(t *testing.T) {
	if got := warningConfig.Required.Cleanup; got != 3*time.Second {
		t.Errorf("warningConfig Cleanup = %s, want 3s", got)
	}
	if got := warningConfig.Required.Buffer; got != 10*time.Second {
		t.Errorf("warningConfig Buffer = %s, want 10s", got)
	}
	if got := warningConfig.DecisionMargin; got != 10*time.Second {
		t.Errorf("warningConfig DecisionMargin = %s, want 10s", got)
	}
}
