package linux

import (
	"github.com/goccy/go-linux/internal/egress"
	"github.com/goccy/go-linux/internal/netrule"
	"github.com/goccy/go-linux/internal/netstack"
)

// NewOnNetwork is New with a host network of the test's making: the
// Config's rules are enforced as in New, and what they let through is
// resolved by lookup and connected by dial.
func NewOnNetwork(config Config, lookup egress.Lookup, dial egress.Dial) (*Machine, error) {
	return boot(config, nil, onNetwork(lookup, dial))
}

// RestoreOnNetwork is Restore with a host network of the test's making.
func RestoreOnNetwork(s *Snapshot, config Config, lookup egress.Lookup, dial egress.Dial) (*Machine, error) {
	return boot(config, s, onNetwork(lookup, dial))
}

func onNetwork(lookup egress.Lookup, dial egress.Dial) func(*netrule.Access, egress.Hooks) netstack.Backend {
	return func(access *netrule.Access, hooks egress.Hooks) netstack.Backend {
		return egress.NewWith(access, hooks, lookup, dial)
	}
}

// Backlog is how many connections a server of the process holds for
// Accept.
const Backlog = backlog
