package networkd

import (
	"strings"
	"testing"
)

const wireGuardOnPPPoE = `    - kind: Interface
      metadata: {name: wan}
      spec: {ifname: eth0}
    - kind: PPPoESession
      metadata: {name: ppp0}
      spec: {interfaceRef: wan, userIDFile: user, passwordFile: password, mtu: 1454}
    - kind: WireGuardTunnel
      metadata: {name: wg0}
      spec: {addresses: ["2001:db8::1/64"], listenPort: 51820, privateKeyFile: secret, egressRef: ppp0}
`

func TestWireGuardFollowsTheUplinkMTU(t *testing.T) {
	out := render(t, load(t, wireGuardOnPPPoE), Runtime{})
	dev := fileNamed(t, out, "50-regied-wg0.netdev")
	if !strings.Contains(dev, "MTUBytes=1374\n") {
		t.Fatal(dev)
	}
}

func TestWireGuardKeepsLANRepliesLocal(t *testing.T) {
	out := render(t, load(t, wireGuardOnPPPoE), Runtime{})
	dev := fileNamed(t, out, "50-regied-wg0.netdev")
	ppp := fileNamed(t, out, "50-regied-ppp0.network")
	if !strings.Contains(dev, "FirewallMark=256\n") {
		t.Fatal(dev)
	}
	if !strings.Contains(ppp, "FirewallMark=256\nTable=main\nSuppressPrefixLength=0\nPriority=99\n") || !strings.Contains(ppp, "FirewallMark=256\nTable=100\nPriority=100\n") {
		t.Fatal(ppp)
	}
}
