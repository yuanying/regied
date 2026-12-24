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

func TestWireGuardRequiresDistinctListeningPorts(t *testing.T) {
	other := strings.NewReplacer("wg0", "wg1", "db8:1", "db8:2").Replace(wg)
	cfg, p := check(t, wg+other, anySecret{})
	if cfg != nil || !strings.Contains(p.String(), "spec.listenPort") || !strings.Contains(p.String(), "WireGuardTunnel/wg0") {
		t.Fatalf("expected a conflict with wg0, got %s", p)
	}
}

func TestWireGuardCannotListenBehindAnIPv4UDPForward(t *testing.T) {
	const forward = `    - kind: PortForward
      metadata: {name: game}
      spec:
        egressRef: pppoe0
        protocol: udp
        portRange: 51819-51821
        target: {address: 192.0.2.8}
`
	base := ifaceWAN + pppoe + wg + "        egressRef: pppoe0\n"
	cfg, p := check(t, base+forward, anySecret{})
	if cfg != nil || !strings.Contains(p.String(), "spec.listenPort") || !strings.Contains(p.String(), "PortForward/game") {
		t.Fatalf("expected DNAT conflict, got %s", p)
	}
}

func TestWireGuardMayShareAPortWithTCPOrIPv6Forwards(t *testing.T) {
	const forwards = `    - kind: PortForward
      metadata: {name: tcp4}
      spec:
        egressRef: pppoe0
        protocol: tcp
        port: 51820
        target: {address: 192.0.2.8}
    - kind: PortForward
      metadata: {name: udp6}
      spec:
        egressRef: pppoe0
        protocol: udp
        port: 51820
        target: {address: "2001:db8::8"}
`
	cfg, p := check(t, ifaceWAN+pppoe+wg+"        egressRef: pppoe0\n"+forwards, anySecret{})
	if cfg == nil {
		t.Fatal(p)
	}
}

func TestWireGuardRefusesDSLiteAsAnInboundUplink(t *testing.T) {
	cfg, p := check(t, ifaceWAN+dslite+wg+"        egressRef: dslite\n", anySecret{})
	if cfg != nil || !strings.Contains(p.String(), "spec.egressRef") {
		t.Fatalf("expected DSLite rejection, got %s", p)
	}
}

func TestWireGuardRefusesStrictSourceValidationWithAPinnedUplink(t *testing.T) {
	d, err := config.Parse(doc(ifaceWAN + pppoe + wg + "        egressRef: pppoe0\n"))
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	d.Spec.Global.SourceValidation = &enabled
	_, err = config.Validate(d, config.WithSecretFiles(anySecret{}))
	if err == nil || !strings.Contains(err.Error(), "sourceValidation") {
		t.Fatalf("expected asymmetric routing rejection, got %v", err)
	}
}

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
