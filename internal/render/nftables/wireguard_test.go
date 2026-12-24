package nftables_test

import (
	"strings"
	"testing"
)

func TestWireGuardZoneNeedsNeitherDNATMarksNorAnAutomaticOpening(t *testing.T) {
	rules := render(t, links+`    - kind: WireGuardTunnel
      metadata: {name: wg0}
      spec: {addresses: ["2001:db8::1/64"], listenPort: 51820, privateKeyFile: secret, egressRef: pppoe0}
    - kind: FirewallZone
      metadata: {name: remote}
      spec: {linkRefs: [wg0]}
`).String()
	if !strings.Contains(rules, "wg0") || strings.Contains(rules, "ct mark") || strings.Contains(rules, "51820") {
		t.Fatal(rules)
	}
}
