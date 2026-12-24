//go:build netns

package netns

import (
	"net/netip"
	"testing"
	"time"
)

// The hidden host has no opening from outside. Force its traffic through
// the tunnel only for this test, not for the prefix/firewall probes.
func TestWireGuardFromInternet(t *testing.T) {
	dst := mustDelegatedAddress(t, netip.MustParsePrefix(firstDelegation), lanSubnetID, hiddenHostToken).String()
	if _, _, err := nsExec(t, nsInternet, cmdTimeout, "", "ip", "-6", "route", "add", dst+"/128", "dev", "wg-client"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, _, err := nsExec(t, nsInternet, cmdTimeout, "", "ip", "-6", "route", "del", dst+"/128", "dev", "wg-client"); err != nil {
			t.Error(err)
		}
	})
	eventually(t, readyTimeout, "IPv6 through WireGuard over PPPoE", func() error {
		_, _, err := nsExec(t, nsInternet, cmdTimeout, "", "ping", "-6", "-c1", "-W2", "-I", "wg-client", dst)
		return err
	})
}

// The same IPv4 endpoint must also answer from inside, without bouncing
// its marked replies out through PPPoE.
func TestWireGuardFromLAN(t *testing.T) {
	eventually(t, readyTimeout, "WireGuard from the LAN", func() error {
		_, _, err := nsExec(t, nsClient, cmdTimeout, "", "ping", "-6", "-c1", "-W2", "-I", "wg-client", "2001:db8:77::1")
		return err
	})
}

func TestWireGuardUnknownPeer(t *testing.T) {
	// A fresh, unlisted key claims the same tunnel address as the LAN peer.
	out, elapsed, err := nsExec(t, nsClient, cmdTimeout, "", "ping", "-6", "-c1", "-W1", "-I", "wg-unknown", "2001:db8:77::1")
	if err == nil || elapsed < time.Second/2 {
		t.Fatalf("expected a silent drop, got %q after %v: %v", out, elapsed, err)
	}
}
