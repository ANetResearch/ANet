package main

import (
	"strings"
	"testing"

	"github.com/ANetResearch/ANet/internal/node"
)

// R-2 of the re-check: anet doctor's node.service line names the variables ANET_SERVICE_ENV gave
// the running node, names only; nothing when there are none or the node does not run.
func TestDoctorNamesTheServiceEnv(t *testing.T) {
	if got := serviceEnvNote(nil); got != "" {
		t.Fatalf("no node: %q", got)
	}
	if got := serviceEnvNote(&node.Status{}); got != "" {
		t.Fatalf("none: %q", got)
	}
	got := serviceEnvNote(&node.Status{ServiceEnv: []string{"B_KEY", "OPENAI_API_KEY"}})
	if got != "; "+node.ServiceEnvList+" passes B_KEY, OPENAI_API_KEY" || strings.Contains(got, "=") {
		t.Fatalf("note %q", got)
	}
}
