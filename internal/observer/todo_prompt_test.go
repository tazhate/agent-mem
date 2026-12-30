package observer

import (
	"strings"
	"testing"
)

// TestObserverClosesDoneTodos fixes the one instruction that lets the observer close a finished
// todo through "replaces": it only acts on memories the batch was shown, so it has to name them.
func TestObserverClosesDoneTodos(t *testing.T) {
	p := systemPrompt("English")
	if !strings.Contains(p, "replaces") || !strings.Contains(p, "EXISTING MEMORIES") {
		t.Fatal("the prompt lost the replaces contract")
	}
	var rule string
	for line := range strings.SplitSeq(p, "\n") {
		if strings.Contains(line, "todo was done") || strings.Contains(strings.ToLower(line), "todo") && strings.Contains(line, "replaces") {
			rule = line
		}
	}
	if rule == "" {
		t.Fatal("no rule tells the model to close a finished todo through replaces")
	}
	if !strings.Contains(rule, "EXISTING todo") || !strings.Contains(rule, `"replaces"`) {
		t.Fatalf("the rule must point at an EXISTING todo and at \"replaces\": %q", rule)
	}
}
