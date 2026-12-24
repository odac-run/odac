package hub

import (
	"strings"
	"testing"
)

// A domain's error page is changed on the server only: the Cloud has no such command yet.
func TestErrorPageActionsAreNotHubCommands(t *testing.T) {
	for name := range newHubFixture(t).h.commands {
		if strings.HasPrefix(name, "domain.errorpage") {
			t.Errorf("%s is open to the Hub", name)
		}
	}
}
