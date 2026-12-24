package networkd

import (
	"strings"
	"testing"
)

func TestWireGuardFollowsTheUplinkMTUAndKeepsLANRepliesLocal(t *testing.T) {
	cfg := load(t, `    - kind: Interface
      metadata: {name: wan}
      spec: {ifname: eth0}
    - kind: PPPoESession
      metadata: {name: ppp0}
      spec: {interfaceRef: wan, userIDFile: user, passwordFile: password, mtu: 1454}
    - kind: WireGuardTunnel
      metadata: {name: wg0}
      spec: {addresses: ["2001:db8::1/64"], listenPort: 51820, privateKeyFile: secret, egressRef: ppp0}
`)
	files := map[string]string{}
	for _, f := range render(t, cfg, Runtime{}).Files {
		files[f.Name] = f.Content
	}
	dev, ppp := files["50-regied-wg0.netdev"], files["50-regied-ppp0.network"]
	if !strings.Contains(dev, "MTUBytes=1374\n") || !strings.Contains(dev, "FirewallMark=256\n") {
		t.Fatal(dev)
	}
	if !strings.Contains(ppp, "FirewallMark=256\nTable=main\nSuppressPrefixLength=0\nPriority=99\n") || !strings.Contains(ppp, "FirewallMark=256\nTable=100\nPriority=100\n") {
		t.Fatal(ppp)
	}
}
