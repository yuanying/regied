package config_test

import (
	"os"
	"strings"
	"testing"

	"github.com/yuanying/regied/internal/config"
)

const wg = `    - kind: WireGuardTunnel
      metadata: {name: wg0}
      spec:
        listenPort: 51820
        privateKeyFile: keyfile
        addresses: ["2001:db8:1::1/64"]
`

func TestWireGuardRejectsAmbiguousOrUnreachablePeers(t *testing.T) {
	const peer = `        peers:
          - name: a
            publicKey: AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
            allowedIPs: ["2001:db8:1::10/124"]
`
	for _, tc := range []struct{ name, key, cidr, field string }{
		{"b", "bad", "2001:db8:1::2/128", "publicKey"},
		{"a", "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=", "2001:db8:1::2/128", "name"},
		{"b", "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=", "2001:db8:1::2/128", "publicKey"},
		{"b", "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=", "2001:db8:1::12/128", "allowedIPs"},
		{"b", "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=", "2001:db8:1::/126", "allowedIPs"},
		{"b", "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=", "2001:db8:2::/64", "allowedIPs"},
	} {
		cfg, p := check(t, wg+peer+"          - name: "+tc.name+"\n            publicKey: "+tc.key+"\n            allowedIPs: [\""+tc.cidr+"\"]\n", anySecret{})
		if cfg != nil || !strings.Contains(p.String(), "peers[1]."+tc.field) {
			t.Errorf("%+v: %s", tc, p)
		}
	}
}

func TestWireGuardRejectsMalformedPrivateKeyWithoutEchoingIt(t *testing.T) {
	file := t.TempDir() + "/key"
	if err := os.WriteFile(file, []byte("do-not-print"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, p := check(t, strings.Replace(wg, "keyfile", file, 1), config.OSFiles{})
	if cfg != nil || !strings.Contains(p.String(), "privateKeyFile") || strings.Contains(p.String(), "do-not-print") {
		t.Fatal("invalid key not safely diagnosed")
	}
}

func TestWireGuardSharesTheExistingIPv4ReturnPair(t *testing.T) {
	before, p := check(t, derivationBase+forwardV4, anySecret{})
	if before == nil {
		t.Fatal(p)
	}
	after, p := check(t, derivationBase+forwardV4+wg+"        egressRef: pppoe0\n", anySecret{})
	if after == nil {
		t.Fatal(p)
	}
	got, want := after.ForwardReturns(), before.ForwardReturns()
	if len(got) != 1 || got[0].Table != want[0].Table || got[0].Mark != want[0].Mark {
		t.Fatalf("before %v, after %v", want, got)
	}
}
