package networkd

import (
	"github.com/yuanying/regied/internal/apis/v1alpha1"
	"github.com/yuanying/regied/internal/config"
)

// KeyPath is the managed copy. The source can stay readable only by root.
func (rt Runtime) KeyPath(name string) string {
	dir := rt.KeyDirectory
	if dir == "" {
		dir = Dir
	}
	return dir + "/" + fileName(name, ".key")
}

func (r *renderer) renderWireGuard(t config.Named[*v1alpha1.WireGuardTunnelSpec]) {
	s := t.Spec
	mtu := s.MTU
	if mtu == 0 {
		mtu = 1420
		if s.EgressRef != "" {
			uplink := r.cfg.Lookup(v1alpha1.KindPPPoESession, s.EgressRef)
			mtu = uplink.Spec.(*v1alpha1.PPPoESessionSpec).MTUOrDefault() - 80
		}
	}
	dev := newUnit(v1alpha1.KindWireGuardTunnel, t.Name)
	netdev := dev.section("NetDev")
	netdev.set("Name", t.Name)
	netdev.set("Kind", "wireguard")
	netdev.setInt("MTUBytes", mtu)
	wg := dev.section("WireGuard")
	wg.set("PrivateKeyFile", r.rt.KeyPath(t.Name))
	wg.setInt("ListenPort", s.ListenPort)
	if ret, ok := r.cfg.ForwardReturn(s.EgressRef, v1alpha1.FamilyIPv4); ok {
		wg.setInt("FirewallMark", int(ret.Mark))
	}
	for _, p := range s.Peers {
		peer := dev.section("WireGuardPeer")
		peer.set("PublicKey", p.PublicKey)
		for _, ip := range p.AllowedIPs {
			peer.set("AllowedIPs", ip.Masked().String())
		}
	}
	r.add(fileName(t.Name, ".netdev"), dev)

	link := newUnit(v1alpha1.KindWireGuardTunnel, t.Name)
	link.section("Match").set("Name", t.Name)
	// The link setting also applies to a tunnel networkd did not just create.
	link.section("Link").setInt("MTUBytes", mtu)
	network := link.section("Network")
	network.setBool("LinkLocalAddressing", false)
	network.setBool("IPv6AcceptRA", false)
	for _, addr := range s.Addresses {
		network.set("Address", addr.String())
	}
	r.add(fileName(t.Name, ".network"), link)
}
