package controller

import (
	"testing"
	"time"
)

// TestWarningConfigCleanupBudget pins the shipped warning budget values.
// See the decision from 10 Dec 2026 in docs/BUILD-NOTES.md.
// Cleanup stays at 3s.
// The slowest measured cleanup took 2.057s.
// The 8s figure came from a node-wide API stall.
// It was never a measured cleanup duration.
// The predict package pins the bands from this budget.
// TestShippedCleanupBudget uses a mirror of this config.
// This test pins the config itself.
// Update the mirror when you change the value here.
// Otherwise, this test fails loudly.
// This stops a silent change to the live bands.
// This test also pins Buffer and the decision margin.
// The decision assigns stall risk to 20s of slack.
// It does not assign that risk to Cleanup.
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
