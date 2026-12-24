package networkd

import (
	"fmt"

	"github.com/yuanying/regied/internal/apis/v1alpha1"
	"github.com/yuanying/regied/internal/config"
)

// The default route of an uplink, and of the table a policy routes into, by family.
const (
	defaultRouteV4 = "0.0.0.0/0"
	defaultRouteV6 = "::/0"
)

// renderDSLiteTunnel writes the ip6tnl and the link configuration that goes with it.
//
// A tunnel whose AFTR name has not been resolved gets neither. An ip6tnl takes its
// remote when the link is created, so there is no tunnel to write without the address,
// and the link's file — its routes, its policy tables — would describe a link that does
// not exist. The whole tunnel waits for the name instead (ADR 0016). A local address cut
// from a delegation that is not there yet is waited for in the same way: the address is
// part of what the link is, and the tunnel an earlier turn wrote is left as it was
// (ADR 0022).
func (r *renderer) renderDSLiteTunnel(tunnel config.Named[*v1alpha1.DSLiteTunnelSpec]) {
	if host, unresolved := r.unresolvedAFTR(tunnel); unresolved {
		r.omit(v1alpha1.KindDSLiteTunnel, tunnel.Name,
			"the AFTR "+host+" to resolve to an IPv6 address",
			fileName(tunnel.Name, ".netdev"), fileName(tunnel.Name, ".network"))
		return
	}
	local, waiting := r.tunnelLocal(tunnel)
	if waiting != "" {
		r.omit(v1alpha1.KindDSLiteTunnel, tunnel.Name, waiting,
			fileName(tunnel.Name, ".netdev"), fileName(tunnel.Name, ".network"))
		return
	}
	r.renderTunnelNetDev(tunnel, local)

	spec := tunnel.Spec
	u := newUnit(v1alpha1.KindDSLiteTunnel, tunnel.Name)
	u.section("Match").set("Name", tunnel.Name)

	network := u.section("Network")
	// The tunnel carries IPv4 and nothing else, so it wants no IPv6 of its own and has
	// no business listening to advertisements.
	network.setBool("LinkLocalAddressing", false)
	network.setBool("IPv6AcceptRA", false)

	if spec.DefaultRoute.InstallEnabled() {
		route := u.section("Route")
		route.set("Destination", defaultRouteV4)
		route.setInt("Metric", spec.DefaultRoute.MetricOrDefault())
	}
	r.renderRoutes(u, v1alpha1.KindDSLiteTunnel, tunnel.Name, spec.Routes)
	r.renderPolicyRouting(u, tunnel.Name)
	r.renderForwardReturnRouting(u, tunnel.Name)

	r.add(fileName(tunnel.Name, ".network"), u)
}

func (r *renderer) renderTunnelNetDev(tunnel config.Named[*v1alpha1.DSLiteTunnelSpec], local string) {
	spec := tunnel.Spec
	u := newUnit(v1alpha1.KindDSLiteTunnel, tunnel.Name)

	netdev := u.section("NetDev")
	netdev.set("Name", tunnel.Name)
	netdev.set("Kind", "ip6tnl")
	netdev.setInt("MTUBytes", spec.MTUOrDefault())

	t := u.section("Tunnel")
	t.set("Mode", "ipip6")
	if local != "" {
		t.set("Local", local)
	}
	if remote, ok := r.tunnelRemote(tunnel); ok {
		t.set("Remote", remote)
	}
	t.setInt("TTL", spec.TTLOrDefault())
	// The encapsulation limit is a destination-options header on every encapsulated
	// packet. It costs eight bytes of an already reduced MTU and buys nothing here,
	// because the far end is a single AFTR rather than a chain of tunnels.
	t.set("EncapsulationLimit", "none")

	r.add(fileName(tunnel.Name, ".netdev"), u)
}

// tunnelLocal is the address the tunnel sends from, or what it waits for.
//
// A literal address is written out. A localAddressFrom naming the underlay becomes
// networkd's slaac, which is the address of the link the tunnel is stacked on. One naming
// any other interface is that interface's one IPv6 address: its literal, or the address
// its fromDelegatedPrefix resolves to in the delegation networkd holds now. systemd 257
// has no way to take that address itself — dhcp_pd arrived in 258 — so regied writes it
// as a literal, and a prefix change rewrites the file and reloads networkd, which changes
// the local address of the tunnel already up (ADR 0011, ADR 0022).
func (r *renderer) tunnelLocal(tunnel config.Named[*v1alpha1.DSLiteTunnelSpec]) (local, waiting string) {
	spec := tunnel.Spec
	if spec.LocalAddress != nil {
		return spec.LocalAddress.String(), ""
	}
	if spec.LocalAddressFrom == nil {
		return "", ""
	}
	if spec.LocalAddressFrom.InterfaceRef == spec.UnderlayRef {
		return "slaac", ""
	}
	named, ok := r.interfaces[spec.LocalAddressFrom.InterfaceRef]
	if !ok {
		r.errorf("DSLiteTunnel/%s: the Interface %q it takes its local address from is not declared", tunnel.Name, spec.LocalAddressFrom.InterfaceRef)
		return "", ""
	}
	for _, address := range named.Spec.Addresses {
		switch {
		case address.IsLiteral() && address.Literal.Addr().Is6():
			r.resolved = append(r.resolved, fmt.Sprintf("DSLiteTunnel/%s: local address %s, declared on Interface/%s",
				tunnel.Name, address.Literal.Addr(), named.Name))
			return address.Literal.Addr().String(), ""
		case address.FromDelegatedPrefix != nil:
			resolved, err := r.rt.DelegatedPrefixes.Address(*address.FromDelegatedPrefix)
			if err != nil {
				return "", err.Error() + ", which the local address of Interface/" + named.Name + " is cut from"
			}
			r.resolved = append(r.resolved, fmt.Sprintf("DSLiteTunnel/%s: local address %s, the address of Interface/%s in %s delegated on Interface/%s",
				tunnel.Name, resolved.Address, named.Name, resolved.Delegation, address.FromDelegatedPrefix.InterfaceRef))
			return resolved.Address.String(), ""
		}
	}
	// Validation refuses an interface that states no IPv6 address for the tunnel.
	r.errorf("DSLiteTunnel/%s: Interface/%s declares no IPv6 address to send from", tunnel.Name, named.Name)
	return "", ""
}

// tunnelRemote is the AFTR. A name is resolved by the apply engine and arrives already
// resolved: an ip6tnl takes its remote when the link is created, so the address is what
// the tunnel is built with and it is reported in dry-run output.
func (r *renderer) tunnelRemote(tunnel config.Named[*v1alpha1.DSLiteTunnelSpec]) (string, bool) {
	spec := tunnel.Spec
	if spec.AFTRAddress != nil {
		return spec.AFTRAddress.String(), true
	}
	if spec.AFTRHost == "" {
		return "", false
	}
	address, ok := r.rt.AFTRAddresses[tunnel.Name]
	if !ok {
		// renderDSLiteTunnel omits the whole tunnel before getting here.
		r.errorf("DSLiteTunnel/%s: the AFTR %s has not been resolved to an address", tunnel.Name, spec.AFTRHost)
		return "", false
	}
	return address.String(), true
}

// unresolvedAFTR is the AFTR name a tunnel was written with whose address was not
// supplied, if there is one. A tunnel written with an address has nothing to wait for.
func (r *renderer) unresolvedAFTR(tunnel config.Named[*v1alpha1.DSLiteTunnelSpec]) (string, bool) {
	spec := tunnel.Spec
	if spec.AFTRAddress != nil || spec.AFTRHost == "" {
		return "", false
	}
	_, ok := r.rt.AFTRAddresses[tunnel.Name]
	return spec.AFTRHost, !ok
}

// renderPPPoESession writes the routes that leave by a link networkd does not own.
//
// pppd creates the link, names it and addresses it; networkd is here because a route has
// to live on the link it leaves by, and pppd's option file cannot carry one. Every kind
// of route goes the same way, so that how a route is installed does not depend on which
// kind of uplink it leaves by: the static routes the session declares, which are the
// same thing an Interface's are, the default route a policy's table needs, and the one
// a port forward's replies go back by. A session that has none of them gets no file at
// all, and its link stays unmanaged.
func (r *renderer) renderPPPoESession(session config.Named[*v1alpha1.PPPoESessionSpec]) {
	if len(session.Spec.Routes) == 0 && len(r.policies[session.Name]) == 0 && len(r.returns[session.Name]) == 0 {
		return
	}
	u := newUnit(v1alpha1.KindPPPoESession, session.Name)
	u.header += `#
# pppd creates this link, names it and addresses it. regied writes this file only for
# the routes that leave by it: the static ones declared on the session, the table an
# EgressRoutePolicy needs, and the table a PortForward's replies go back by.
# KeepConfiguration keeps networkd from dropping what pppd installed.
`
	u.section("Match").set("Name", session.Name)
	// Everything on this link — the address, the peer, the default route in the main
	// table — was put there by pppd. networkd is told to leave all of it alone.
	u.section("Network").setBool("KeepConfiguration", true)

	r.renderRoutes(u, v1alpha1.KindPPPoESession, session.Name, session.Spec.Routes)
	r.renderPolicyRouting(u, session.Name)
	r.renderForwardReturnRouting(u, session.Name)

	r.add(fileName(session.Name, ".network"), u)
}

// renderPolicyRouting writes both halves of every policy that leaves by this uplink: the
// default route in the policy's own table, and the rule that selects the table by mark.
//
// The rule's priority is the table number. Both are derived together and are unique by
// construction, and the range they are allocated from sits between the rule the kernel
// keeps for the local table and the one it keeps for main, which is where a rule has to
// be to have any effect.
func (r *renderer) renderPolicyRouting(u *unit, egress string) {
	for _, p := range r.policies[egress] {
		renderTableAndRule(u, p.spec.FamilyOrDefault(), p.routing.Table, p.routing.Mark)
	}
}

// renderForwardReturnRouting writes the table a port forward's reply goes back by, and
// the rule that selects it by the mark saved on the connection, for every family a
// forward is published on this uplink in. It is the same shape as a policy's, after the
// policies, and it is what makes the reply leave by the uplink the connection arrived on
// rather than by the one the answering host's own traffic does (ADR 0020).
func (r *renderer) renderForwardReturnRouting(u *unit, egress string) {
	for _, ret := range r.returns[egress] {
		if ret.WireGuard {
			// A roaming client can reach the same endpoint from the LAN.
			// Look for a specific route before the uplink default (ADR 0027).
			rule := u.section("RoutingPolicyRule")
			rule.set("Family", string(ret.Family))
			rule.setInt("FirewallMark", int(ret.Mark))
			rule.set("Table", "main")
			rule.setInt("SuppressPrefixLength", 0)
			rule.setInt("Priority", ret.Table-1)
		}
		renderTableAndRule(u, ret.Family, ret.Table, ret.Mark)
	}
}

// renderTableAndRule is one routing table holding this link's default route, and the
// rule selecting that table by mark.
func renderTableAndRule(u *unit, family v1alpha1.Family, table int, mark uint32) {
	destination := defaultRouteV4
	if family == v1alpha1.FamilyIPv6 {
		destination = defaultRouteV6
	}

	route := u.section("Route")
	route.set("Destination", destination)
	route.setInt("Table", table)

	rule := u.section("RoutingPolicyRule")
	rule.set("Family", string(family))
	rule.setInt("FirewallMark", int(mark))
	rule.setInt("Table", table)
	rule.setInt("Priority", table)
}
