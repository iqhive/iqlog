package iqlog

import "testing"

// The logger opens the source "iqlog" when ApplicationName is empty, so that
// is the one InstallEventLogSource("") has to register. An empty name reaches
// the registry as the key of the whole Application log.
func TestEventLogSourceOfUnnamedApplication(t *testing.T) {
	for name, want := range map[string]string{"": "iqlog", "billing": "billing"} {
		if got := eventLogSource(name); got != want {
			t.Errorf("eventLogSource(%q) = %q, want %q", name, got, want)
		}
	}
}
