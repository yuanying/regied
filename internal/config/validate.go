package config

import (
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/yuanying/regied/internal/apis/v1alpha1"
)

// Validate says whether a parsed document is coherent, and returns the model that
// follows from it.
//
// It reports everything it finds in one pass. A document with six mistakes in it should
// take one run to see all six.
func Validate(document *v1alpha1.NetworkConfig, opts ...Option) (*Config, error) {
	v := &validator{document: document, files: resolveOptions(opts).files}

	v.buildIndex()
	v.checkDocument()
	v.checkSingletons()
	for _, resource := range v.order {
		v.checkResource(resource)
	}
	v.checkLinkNames()
	v.checkDuplicateDNSRecords()
	v.checkPortForwardOverlaps()
	v.checkBridgeMembers()
	v.checkDerivationCycles()
	routing := v.deriveRouting()

	if v.problems.HasErrors() {
		return nil, &ValidationError{Problems: v.problems}
	}
	return &Config{
		document: document,
		order:    v.order,
		byKind:   v.byKind,
		index:    v.index,
		routing:  routing.policies,
		returns:  routing.returns,
		warnings: v.problems.Warnings(),
	}, nil
}

type validator struct {
	document *v1alpha1.NetworkConfig
	files    FileChecker
	problems Problems

	order  []*v1alpha1.Resource
	byKind map[v1alpha1.ResourceKind][]*v1alpha1.Resource
	index  map[v1alpha1.ResourceKind]map[string]*v1alpha1.Resource
}

// buildIndex indexes the resources by kind and name, reporting a name used twice within
// a kind. The first of a pair keeps the name, so that everything referring to it still
// resolves and the run reports the duplicate rather than a cascade behind it.
func (v *validator) buildIndex() {
	v.byKind = make(map[v1alpha1.ResourceKind][]*v1alpha1.Resource)
	v.index = make(map[v1alpha1.ResourceKind]map[string]*v1alpha1.Resource)

	for i := range v.document.Spec.Resources {
		resource := &v.document.Spec.Resources[i]
		v.order = append(v.order, resource)
		v.byKind[resource.Kind] = append(v.byKind[resource.Kind], resource)

		name := resource.Metadata.Name
		if name == "" {
			v.errorf(resource, "metadata.name", "required")
			continue
		}
		byName := v.index[resource.Kind]
		if byName == nil {
			byName = make(map[string]*v1alpha1.Resource)
			v.index[resource.Kind] = byName
		}
		if _, taken := byName[name]; taken {
			v.errorf(resource, "metadata.name", "another %s is already named %q", resource.Kind, name)
			continue
		}
		byName[name] = resource
	}
}

func (v *validator) checkDocument() {
	if v.document.Metadata.Name == "" {
		v.errorf(nil, "metadata.name", "required")
	}
	// Policy routing makes return paths asymmetric by design, and strict reverse path
	// filtering drops exactly that traffic.
	if v.document.Spec.Global.SourceValidationEnabled() && len(v.byKind[v1alpha1.KindEgressRoutePolicy]) > 0 {
		v.errorf(nil, "spec.global.sourceValidation",
			"cannot be true while an EgressRoutePolicy is declared: policy routing makes return paths asymmetric, and reverse path filtering drops exactly that traffic")
	}
}

// checkSingletons refuses a second resource of a kind a host can only have one of.
//
// One dnsmasq serves the host, and it has one cache and one set of upstreams, so a
// second DNSForwarder asks the process for something it cannot do. The kind is shaped to
// need only one: listenOn, upstreams, conditional and staticHosts are all lists.
func (v *validator) checkSingletons() {
	forwarders := v.byKind[v1alpha1.KindDNSForwarder]
	if len(forwarders) < 2 {
		return
	}
	for _, resource := range forwarders[1:] {
		v.errorf(resource, "", "a host has at most one DNSForwarder, and %q is already declared: one dnsmasq serves the host, and it has one cache and one set of upstreams",
			forwarders[0].Metadata.Name)
	}
}

func (v *validator) checkResource(resource *v1alpha1.Resource) {
	switch spec := resource.Spec.(type) {
	case *v1alpha1.InterfaceSpec:
		v.checkInterface(resource, spec)
	case *v1alpha1.PPPoESessionSpec:
		v.checkPPPoESession(resource, spec)
	case *v1alpha1.WireGuardTunnelSpec:
		v.checkWireGuard(resource, spec)
	case *v1alpha1.DSLiteTunnelSpec:
		v.checkDSLiteTunnel(resource, spec)
	case *v1alpha1.EgressRoutePolicySpec:
		v.checkEgressRoutePolicy(resource, spec)
	case *v1alpha1.IPAddressSetSpec:
		v.checkIPAddressSet(resource, spec)
	case *v1alpha1.FirewallZoneSpec:
		v.checkFirewallZone(resource, spec)
	case *v1alpha1.FirewallPolicySpec:
		v.checkFirewallPolicy(resource, spec)
	case *v1alpha1.SourceNATSpec:
		v.checkSourceNAT(resource, spec)
	case *v1alpha1.PortForwardSpec:
		v.checkPortForward(resource, spec)
	case *v1alpha1.DHCPServerSpec:
		v.checkDHCPServer(resource, spec)
	case *v1alpha1.DNSForwarderSpec:
		v.checkDNSForwarder(resource, spec)
	case *v1alpha1.DNSRecordSetSpec:
		v.checkDNSRecordSet(resource, spec)
	}
}

// --- the kinds -------------------------------------------------------------------

func (v *validator) checkInterface(resource *v1alpha1.Resource, spec *v1alpha1.InterfaceSpec) {
	v.required(resource, "spec.ifname", spec.Ifname != "")

	fromAdvertisement := false
	for i, address := range spec.Addresses {
		field := fmt.Sprintf("spec.addresses[%d]", i)
		if address.IsLiteral() {
			continue
		}
		if advertised := address.FromRouterAdvertisement; advertised != nil {
			// networkd takes one token per link, and the address's source is meant to be
			// readable in one place.
			if fromAdvertisement {
				v.errorf(resource, field+".fromRouterAdvertisement",
					"an Interface takes at most one token from the router advertisement")
			}
			fromAdvertisement = true
			if v.required(resource, field+".fromRouterAdvertisement.token", advertised.Token != "") &&
				!isInterfaceIdentifier(advertised.Token) {
				v.errorf(resource, field+".fromRouterAdvertisement.token",
					"%q is not an interface identifier; write the host part of an IPv6 address, e.g. \"::1\"", advertised.Token)
			}
			continue
		}
		derived := address.FromDelegatedPrefix
		upstream := v.checkDelegationSource(resource, field+".fromDelegatedPrefix", derived)
		// On a router networkd derives the address, and makes up the host part when there
		// is no token. Through an advertised delegation regied writes the address itself,
		// and has no host part to make up (ADR 0023).
		if upstream != nil && upstream.AdvertisedDelegationOf() != nil && derived.Token == "" {
			v.errorf(resource, field+".fromDelegatedPrefix.token",
				"the Interface %q is advertised its prefix rather than delegated one, so this address is written as the value it resolves to and needs a token",
				derived.InterfaceRef)
		}
	}
	v.checkAdvertisedDelegation(resource, spec, fromAdvertisement)

	v.checkRoutes(resource, "spec.routes", spec.Routes, true)

	if spec.DHCPv6 != nil && spec.DHCPv6.PrefixDelegation != nil {
		delegation := spec.DHCPv6.PrefixDelegation
		v.required(resource, "spec.dhcpv6.prefixDelegation.prefixLength", delegation.PrefixLength != nil)
		if delegation.DUIDFile != "" {
			v.checkFile(resource, "spec.dhcpv6.prefixDelegation.duidFile", delegation.DUIDFile)
		} else {
			// A line being brought up for the first time has no DUID to carry over, so
			// this is legitimate. A host replacing one that already holds a delegation
			// and omitting it is delegated a different prefix, quietly.
			v.warnf(resource, "spec.dhcpv6.prefixDelegation.duidFile",
				"not set; networkd will send a DUID of its own, and a host replacing one that already holds a delegation will be delegated a different prefix")
		}
	}

	if spec.IPv6 != nil && spec.IPv6.Advertise != nil {
		v.required(resource, "spec.ipv6.advertise.mode", spec.IPv6.Advertise.Mode != "")
	}

	if spec.WakeOnLan != nil {
		v.checkWakeOnLan(resource, spec)
	}
}

// checkAdvertisedDelegation checks what a downstream host needs to read its delegation:
// a length, and the address taken from the advertisement it is read from. A link running
// a prefix-delegation client already knows its delegation, and two sources for one would
// leave which of them a value is cut from unstated (ADR 0023).
func (v *validator) checkAdvertisedDelegation(resource *v1alpha1.Resource, spec *v1alpha1.InterfaceSpec, fromAdvertisement bool) {
	const field = "spec.ipv6.advertisedDelegation"
	advertised := spec.AdvertisedDelegationOf()
	if advertised == nil {
		return
	}
	if v.required(resource, field+".prefixLength", advertised.PrefixLength != nil) {
		if length := *advertised.PrefixLength; length < 1 || length > DelegatedSubnetBits {
			v.errorf(resource, field+".prefixLength", "%d is not the length of a delegation; it is between 1 and %d",
				length, DelegatedSubnetBits)
		}
	}
	if !fromAdvertisement {
		v.errorf(resource, field, "the advertised prefix is read from the address taken from the router advertisement, and this Interface declares none; add a fromRouterAdvertisement address")
	}
	if spec.DHCPv6 != nil && spec.DHCPv6.PrefixDelegation != nil {
		v.errorf(resource, field, "this Interface runs a prefix-delegation client, which is where its delegation comes from; declare one or the other")
	}
}

// checkWakeOnLan refuses what networkd would not read as one mode, and a link with no NIC
// to wake. A member of a bridge is a NIC, and declares it like any other.
func (v *validator) checkWakeOnLan(resource *v1alpha1.Resource, spec *v1alpha1.InterfaceSpec) {
	const field = "spec.wakeOnLan"
	if len(spec.WakeOnLan) == 0 {
		v.errorf(resource, field, `names no mode; write "off" to turn Wake-on-LAN off`)
		return
	}
	if spec.Bridge != nil {
		v.errorf(resource, field, "a bridge has no NIC to wake")
	}

	seen := make(map[v1alpha1.WakeOnLanMode]bool, len(spec.WakeOnLan))
	for _, mode := range spec.WakeOnLan {
		if seen[mode] {
			v.errorf(resource, field, "%q is listed twice", mode)
			continue
		}
		seen[mode] = true
	}
	// networkd reads off only as the whole value. Written beside another word it is an
	// unknown word, and the line is ignored with a warning in udev's log, not here.
	if seen[v1alpha1.WakeOnLanOff] && len(seen) > 1 {
		v.errorf(resource, field, "%q turns Wake-on-LAN off and cannot be listed with other modes", v1alpha1.WakeOnLanOff)
	}
	// The password is what SecureOn is for, and it would be a secret the declaration may
	// only name a file for (ADR 0003). Until a configuration needs one, the NIC keeps
	// whatever it holds, which is worth hearing before the apply.
	if seen[v1alpha1.WakeOnLanSecureOn] {
		v.warnf(resource, field, "secureon is set with no password; the NIC keeps whatever SecureOn password it already holds, and there is no field for one")
	}
}

func (v *validator) checkPPPoESession(resource *v1alpha1.Resource, spec *v1alpha1.PPPoESessionSpec) {
	if v.required(resource, "spec.interfaceRef", spec.InterfaceRef != "") {
		v.resolveInterface(resource, "spec.interfaceRef", spec.InterfaceRef)
	}
	if v.required(resource, "spec.userIDFile", spec.UserIDFile != "") {
		v.checkFile(resource, "spec.userIDFile", spec.UserIDFile)
	}
	if v.required(resource, "spec.passwordFile", spec.PasswordFile != "") {
		v.checkFile(resource, "spec.passwordFile", spec.PasswordFile)
	}
	v.checkRoutes(resource, "spec.routes", spec.Routes, false)
}

func (v *validator) checkDSLiteTunnel(resource *v1alpha1.Resource, spec *v1alpha1.DSLiteTunnelSpec) {
	if v.required(resource, "spec.underlayRef", spec.UnderlayRef != "") {
		v.resolveInterface(resource, "spec.underlayRef", spec.UnderlayRef)
	}

	if v.exactlyOne(resource, "localAddressFrom", "localAddress", spec.LocalAddressFrom != nil, spec.LocalAddress != nil) &&
		spec.LocalAddressFrom != nil {
		if v.required(resource, "spec.localAddressFrom.interfaceRef", spec.LocalAddressFrom.InterfaceRef != "") {
			named := v.resolveInterface(resource, "spec.localAddressFrom.interfaceRef", spec.LocalAddressFrom.InterfaceRef)
			// The underlay keeps meaning networkd's own address of the link the tunnel
			// is stacked on. Any other interface lends the address its declaration
			// states, so the declaration has to state exactly one (ADR 0022).
			if named != nil && spec.LocalAddressFrom.InterfaceRef != spec.UnderlayRef {
				v.checkTunnelLocalAddress(resource, spec.LocalAddressFrom.InterfaceRef, named.Spec.(*v1alpha1.InterfaceSpec))
			}
		}
	}
	v.exactlyOne(resource, "aftrHost", "aftrAddress", spec.AFTRHost != "", spec.AFTRAddress != nil)

	v.checkRoutes(resource, "spec.routes", spec.Routes, false)
}

// checkTunnelLocalAddress refuses an interface whose declaration does not state the one
// IPv6 address a tunnel would send from. No address, or two, leaves the choice unstated.
// An address from the router advertisement is a host that is not the router, which has no
// use for a tunnel of its own. A delegated address without a token is one networkd makes
// up from the link's hardware address, which regied cannot know and so cannot write into
// the tunnel.
func (v *validator) checkTunnelLocalAddress(resource *v1alpha1.Resource, name string, named *v1alpha1.InterfaceSpec) {
	const field = "spec.localAddressFrom.interfaceRef"
	var ipv6 []v1alpha1.InterfaceAddress
	for _, address := range named.Addresses {
		if address.IsLiteral() && !address.Literal.Addr().Is6() {
			continue
		}
		ipv6 = append(ipv6, address)
	}
	switch {
	case len(ipv6) == 0:
		v.errorf(resource, field, "the Interface %q declares no IPv6 address for the tunnel to send from", name)
	case len(ipv6) > 1:
		v.errorf(resource, field, "the Interface %q declares %d IPv6 addresses, and which one the tunnel sends from is not stated", name, len(ipv6))
	case ipv6[0].FromRouterAdvertisement != nil:
		v.errorf(resource, field, "the Interface %q takes its IPv6 address from the router advertisement, which is a host behind a router, not one that runs a tunnel", name)
	case ipv6[0].FromDelegatedPrefix != nil && ipv6[0].FromDelegatedPrefix.Token == "":
		v.errorf(resource, field, "the Interface %q derives its IPv6 address without a token, so the address is networkd's to choose and cannot be written into the tunnel; give it a token", name)
	}
}

func (v *validator) checkEgressRoutePolicy(resource *v1alpha1.Resource, spec *v1alpha1.EgressRoutePolicySpec) {
	v.required(resource, "spec.priority", spec.Priority != nil)
	if v.required(resource, "spec.egressRef", spec.EgressRef != "") {
		v.resolveUplink(resource, "spec.egressRef", spec.EgressRef)
	}
	if len(spec.SourceRanges) == 0 && len(spec.SourceAddressSetRefs) == 0 {
		v.errorf(resource, "spec", "at least one of sourceRanges and sourceAddressSetRefs is required")
	}
	for i, ref := range spec.SourceAddressSetRefs {
		v.resolveAddressSet(resource, fmt.Sprintf("spec.sourceAddressSetRefs[%d]", i), ref, spec.FamilyOrDefault())
	}

	// Priority is what orders the routing policy rules within a family. Two policies
	// sharing one leaves the order to whatever the kernel does with a tie.
	if spec.Priority == nil {
		return
	}
	for _, other := range v.byKind[v1alpha1.KindEgressRoutePolicy] {
		if other == resource {
			break
		}
		otherSpec, ok := other.Spec.(*v1alpha1.EgressRoutePolicySpec)
		if !ok || otherSpec.Priority == nil {
			continue
		}
		if otherSpec.FamilyOrDefault() == spec.FamilyOrDefault() && *otherSpec.Priority == *spec.Priority {
			v.errorf(resource, "spec.priority", "the %s EgressRoutePolicy %q already has priority %d",
				spec.FamilyOrDefault(), other.Metadata.Name, *spec.Priority)
			break
		}
	}
}

func (v *validator) checkIPAddressSet(resource *v1alpha1.Resource, spec *v1alpha1.IPAddressSetSpec) {
	v.required(resource, "spec.family", spec.Family != "")
	if len(spec.Addresses) == 0 && len(spec.Networks) == 0 {
		v.errorf(resource, "spec", "at least one of addresses and networks is required")
	}
	if spec.Family == "" {
		return
	}
	for i, address := range spec.Addresses {
		field := fmt.Sprintf("spec.addresses[%d]", i)
		if address.IsDerived() {
			v.checkDerivedSetEntry(resource, field, "an address", spec.Family)
			v.checkDerivedAddress(resource, field+".fromDelegatedPrefix", address.FromDelegatedPrefix)
			continue
		}
		if familyOf(address.Literal.Addr) != spec.Family {
			v.errorf(resource, field, "%s is not %s", address.Literal, spec.Family)
		}
	}
	for i, network := range spec.Networks {
		field := fmt.Sprintf("spec.networks[%d]", i)
		if network.IsDerived() {
			v.checkDerivedSetEntry(resource, field, "a network", spec.Family)
			v.checkDerivedSubnet(resource, field+".fromDelegatedPrefix", "a network", network.FromDelegatedPrefix)
			continue
		}
		if familyOf(network.Literal.Addr()) != spec.Family {
			v.errorf(resource, field, "%s is not %s", network.Literal, spec.Family)
		}
	}
}

// checkDerivedSetEntry refuses an entry cut from the delegated prefix in a set of the
// other family. A delegated prefix is IPv6, whatever the set says.
func (v *validator) checkDerivedSetEntry(resource *v1alpha1.Resource, field, what string, family v1alpha1.Family) {
	if family != v1alpha1.FamilyIPv6 {
		v.errorf(resource, field, "%s cut from the delegated prefix is %s, and the set is %s", what, v1alpha1.FamilyIPv6, family)
	}
}

func (v *validator) checkFirewallZone(resource *v1alpha1.Resource, spec *v1alpha1.FirewallZoneSpec) {
	if resource.Metadata.Name == v1alpha1.SelfZone {
		v.errorf(resource, "metadata.name", "%q is reserved for the host itself", v1alpha1.SelfZone)
	}
	if !v.required(resource, "spec.linkRefs", len(spec.LinkRefs) > 0) {
		return
	}
	for i, ref := range spec.LinkRefs {
		v.resolveLink(resource, fmt.Sprintf("spec.linkRefs[%d]", i), ref)
	}
}

func (v *validator) checkFirewallPolicy(resource *v1alpha1.Resource, spec *v1alpha1.FirewallPolicySpec) {
	if v.required(resource, "spec.from", spec.From != "") {
		if spec.From == v1alpha1.SelfZone {
			// The netfilter hook follows from the pair, and nothing here filters what
			// the host itself sends.
			v.errorf(resource, "spec.from", "%q cannot be a policy's source: nothing here filters what the host itself sends", v1alpha1.SelfZone)
		} else {
			v.resolveZone(resource, "spec.from", spec.From)
		}
	}
	if v.required(resource, "spec.to", spec.To != "") && spec.To != v1alpha1.SelfZone {
		v.resolveZone(resource, "spec.to", spec.To)
	}
	v.required(resource, "spec.defaultAction", spec.DefaultAction != "")

	for i, rule := range spec.Rules {
		field := fmt.Sprintf("spec.rules[%d]", i)
		v.required(resource, field+".name", rule.Name != "")
		v.required(resource, field+".action", rule.Action != "")
		for j, ref := range rule.SourceAddressSetRefs {
			v.resolveAddressSet(resource, fmt.Sprintf("%s.sourceAddressSetRefs[%d]", field, j), ref, rule.Family)
		}
		for j, ref := range rule.DestinationAddressSetRefs {
			v.resolveAddressSet(resource, fmt.Sprintf("%s.destinationAddressSetRefs[%d]", field, j), ref, rule.Family)
		}
	}

	// Only one policy may exist for a given pair, or the two would both be dispatched to
	// and the second would never be reached.
	for _, other := range v.byKind[v1alpha1.KindFirewallPolicy] {
		if other == resource {
			break
		}
		otherSpec, ok := other.Spec.(*v1alpha1.FirewallPolicySpec)
		if ok && otherSpec.From == spec.From && otherSpec.To == spec.To {
			v.errorf(resource, "spec", "the FirewallPolicy %q already covers %s to %s", other.Metadata.Name, spec.From, spec.To)
			break
		}
	}
}

func (v *validator) checkSourceNAT(resource *v1alpha1.Resource, spec *v1alpha1.SourceNATSpec) {
	if !v.required(resource, "spec.egressRef", spec.EgressRef != "") {
		return
	}
	uplink := v.resolveUplink(resource, "spec.egressRef", spec.EgressRef)
	if uplink != nil && uplink.Kind == v1alpha1.KindDSLiteTunnel {
		// The AFTR translates at the far end; a masquerade here would translate twice.
		v.errorf(resource, "spec.egressRef", "the DSLiteTunnel %q is translated by the AFTR, so translating here would translate twice", spec.EgressRef)
	}
}

func (v *validator) checkPortForward(resource *v1alpha1.Resource, spec *v1alpha1.PortForwardSpec) {
	if v.required(resource, "spec.egressRef", spec.EgressRef != "") {
		uplink := v.resolveUplink(resource, "spec.egressRef", spec.EgressRef)
		if uplink != nil && uplink.Kind == v1alpha1.KindDSLiteTunnel {
			// The AFTR holds the address the outside world would have to reach.
			v.errorf(resource, "spec.egressRef", "nothing can be published through the DSLiteTunnel %q: it is translated at the far end", spec.EgressRef)
		}
	}
	if v.required(resource, "spec.protocol", !spec.Protocol.IsZero()) &&
		spec.Protocol.Name != "tcp" && spec.Protocol.Name != "udp" {
		v.errorf(resource, "spec.protocol", "a port forward is tcp or udp, not %s", spec.Protocol)
	}
	listens := v.exactlyOne(resource, "port", "portRange", spec.Port != nil, spec.PortRange != nil)

	if spec.Target == nil || !spec.Target.Address.IsValid() {
		v.errorf(resource, "spec.target.address", "required")
		return
	}
	v.exclusive(resource, "spec.target", "port", "portRange", spec.Target.Port != nil, spec.Target.PortRange != nil)
	// A range has to be translated onto a range of the same width. Where the widths
	// differ, which outside port lands on which inside one is decided by the kernel and
	// written down nowhere, so reading the configuration stops telling you what the host
	// does. Leaving the target ports out keeps the width by construction.
	if !listens {
		return
	}
	listen, target := spec.Ports(), spec.TargetPorts()
	if listen.Width() == target.Width() {
		return
	}
	field := "spec.target.port"
	if spec.Target.PortRange != nil {
		field = "spec.target.portRange"
	}
	v.errorf(resource, field, "%s covers %s, but the forward listens on %s, which covers %d",
		target, ports(target.Width()), listen, listen.Width())
}

// checkPortForwardOverlaps refuses two forwards that would listen on the same port of
// the same uplink for the same protocol and family. The listening address is the
// uplink's, and the family is the target's, so the uplink, the family, the protocol and
// the ports are the whole of what a forward matches on. Where
// two of them share a port, the destination-NAT rule evaluated first takes every packet
// and the other never matches: which host is reached is decided by rule order, which is
// written nowhere. Forwards that touch end to end, or differ in protocol or uplink, do
// not compete.
func (v *validator) checkPortForwardOverlaps() {
	var seen []*v1alpha1.Resource
	for _, resource := range v.byKind[v1alpha1.KindPortForward] {
		spec, ok := resource.Spec.(*v1alpha1.PortForwardSpec)
		if !ok || spec.EgressRef == "" || spec.Protocol.IsZero() || (spec.Port == nil) == (spec.PortRange == nil) ||
			spec.Target == nil || !spec.Target.Address.IsValid() {
			continue
		}
		listen := spec.Ports()
		for _, earlier := range seen {
			other := earlier.Spec.(*v1alpha1.PortForwardSpec)
			if other.EgressRef != spec.EgressRef || other.Protocol.Name != spec.Protocol.Name ||
				familyOf(other.Target.Address.Addr) != familyOf(spec.Target.Address.Addr) {
				continue
			}
			theirs := other.Ports()
			shared := v1alpha1.PortSpec{From: max(listen.From, theirs.From), To: min(listen.To, theirs.To)}
			if shared.From > shared.To {
				continue
			}
			field := "spec.port"
			if spec.PortRange != nil {
				field = "spec.portRange"
			}
			v.errorf(resource, field,
				"%s/%s on %s overlaps %s, which listens on %s/%s; they share %s, and which of the two a packet would reach is decided by rule order, which is written nowhere",
				listen, spec.Protocol.Name, spec.EgressRef, earlier.Ref(), theirs, other.Protocol.Name, shared)
		}
		seen = append(seen, resource)
	}
}

func ports(n int) string {
	if n == 1 {
		return "1 port"
	}
	return fmt.Sprintf("%d ports", n)
}

func (v *validator) checkDHCPServer(resource *v1alpha1.Resource, spec *v1alpha1.DHCPServerSpec) {
	var iface *v1alpha1.Resource
	if v.required(resource, "spec.interfaceRef", spec.InterfaceRef != "") {
		iface = v.resolveInterface(resource, "spec.interfaceRef", spec.InterfaceRef)
	}
	hasSubnet := v.required(resource, "spec.subnet", spec.Subnet.IsValid())

	hasPool := v.required(resource, "spec.pool", spec.Pool != nil)
	if hasPool {
		hasPool = v.required(resource, "spec.pool.start", spec.Pool.Start.IsValid()) &&
			v.required(resource, "spec.pool.end", spec.Pool.End.IsValid())
	}
	if hasPool && spec.Pool.End.Less(spec.Pool.Start.Addr) {
		v.errorf(resource, "spec.pool", "%s-%s ends before it starts", spec.Pool.Start, spec.Pool.End)
		hasPool = false
	}

	for i, mapping := range spec.StaticMappings {
		field := fmt.Sprintf("spec.staticMappings[%d]", i)
		v.required(resource, field+".name", mapping.Name != "")
		v.required(resource, field+".macAddress", len(mapping.MACAddress.HardwareAddr) > 0)
		if !v.required(resource, field+".address", mapping.Address.IsValid()) {
			continue
		}
		// Which side of the pool boundary a mapping falls on is a routing decision where
		// policy routing selects an uplink by source range, so it is worth being exact.
		if hasSubnet && !spec.Subnet.Masked().Contains(mapping.Address.Addr) {
			v.errorf(resource, field+".address", "%s is not inside %s", mapping.Address, spec.Subnet)
		}
		if hasPool && !mapping.Address.Less(spec.Pool.Start.Addr) && !spec.Pool.End.Less(mapping.Address.Addr) {
			v.errorf(resource, field+".address", "%s is inside the pool %s-%s", mapping.Address, spec.Pool.Start, spec.Pool.End)
		}
	}

	if spec.IPv6 == nil {
		return
	}
	v.required(resource, "spec.ipv6.mode", spec.IPv6.Mode != "")
	if iface == nil {
		return
	}
	// The advertisement is what tells a client to ask DHCPv6 for the rest. Without the
	// O flag, nothing ever asks.
	ifaceSpec := iface.Spec.(*v1alpha1.InterfaceSpec)
	advertises := ifaceSpec.IPv6 != nil && ifaceSpec.IPv6.Advertise != nil &&
		ifaceSpec.IPv6.Advertise.OtherInformationEnabled()
	if !advertises {
		v.warnf(resource, "spec.ipv6", "the Interface %q does not advertise otherInformation, so nothing will ask for this", spec.InterfaceRef)
	}
}

func (v *validator) checkDNSForwarder(resource *v1alpha1.Resource, spec *v1alpha1.DNSForwarderSpec) {
	if v.required(resource, "spec.listenOn", len(spec.ListenOn) > 0) {
		for i, ref := range spec.ListenOn {
			if ref == v1alpha1.LoopbackLink {
				continue
			}
			v.resolveLink(resource, fmt.Sprintf("spec.listenOn[%d]", i), ref)
		}
	}
	v.required(resource, "spec.upstreams", len(spec.Upstreams) > 0)

	for i, conditional := range spec.Conditional {
		field := fmt.Sprintf("spec.conditional[%d]", i)
		v.required(resource, field+".domain", conditional.Domain != "")
		v.required(resource, field+".servers", len(conditional.Servers) > 0)
	}
	for i, host := range spec.StaticHosts {
		field := fmt.Sprintf("spec.staticHosts[%d]", i)
		v.required(resource, field+".name", host.Name != "")
		v.required(resource, field+".address", host.Address.IsValid())
	}
}

// checkRoutes checks a link's static routes. Only an Interface's routes may be cut from
// the delegated prefix: an uplink's routes lead outward, and nothing outward is inside the
// prefix the provider delegated to this host (ADR 0021).
func (v *validator) checkRoutes(resource *v1alpha1.Resource, field string, routes []v1alpha1.Route, derivable bool) {
	for i, route := range routes {
		entry := fmt.Sprintf("%s[%d]", field, i)
		destination := route.Destination
		v.required(resource, entry+".destination", destination.Literal.IsValid() || destination.IsDerived())
		if destination.IsDerived() {
			if derivable {
				v.checkDerivedSubnet(resource, entry+".destination.fromDelegatedPrefix", "a destination", destination.FromDelegatedPrefix)
			} else {
				v.errorf(resource, entry+".destination", "only an Interface's routes may be cut from the delegated prefix")
			}
		}
		if route.Via != nil && route.Via.IsDerived() {
			if derivable {
				v.checkDerivedAddress(resource, entry+".via.fromDelegatedPrefix", route.Via.FromDelegatedPrefix)
			} else {
				v.errorf(resource, entry+".via", "only an Interface's routes may be cut from the delegated prefix")
			}
		}
	}
}

// checkDerivedAddress checks a fromDelegatedPrefix written where an address is wanted.
// The token is the host half, and without it the value would be a subnet (ADR 0021).
func (v *validator) checkDerivedAddress(resource *v1alpha1.Resource, field string, derived *v1alpha1.DelegatedPrefixAddr) {
	if v.required(resource, field+".token", derived.Token != "") && !isInterfaceIdentifier(derived.Token) {
		v.errorf(resource, field+".token",
			"%q is not an interface identifier; write the host part of an IPv6 address, e.g. \"::1\"", derived.Token)
	}
	v.checkDelegationSource(resource, field, derived)
}

// checkDerivedSubnet checks a fromDelegatedPrefix written where a subnet is wanted. A
// token would make it an address, so it is refused rather than ignored (ADR 0021).
func (v *validator) checkDerivedSubnet(resource *v1alpha1.Resource, field, what string, derived *v1alpha1.DelegatedPrefixAddr) {
	if derived.Token != "" {
		v.errorf(resource, field+".token",
			"%s is a /%d subnet of the delegation and takes no token; leave it out", what, DelegatedSubnetBits)
	}
	v.checkDelegationSource(resource, field, derived)
}

// checkDelegationSource checks what every fromDelegatedPrefix has in common: which
// subnet, and the interface whose delegation it is cut from. It hands back that
// interface, or nil when it cannot be resolved.
func (v *validator) checkDelegationSource(resource *v1alpha1.Resource, field string, derived *v1alpha1.DelegatedPrefixAddr) *v1alpha1.InterfaceSpec {
	if !v.required(resource, field+".interfaceRef", derived.InterfaceRef != "") {
		return nil
	}
	v.required(resource, field+".subnetID", derived.SubnetID != nil)

	upstream := v.resolveInterface(resource, field+".interfaceRef", derived.InterfaceRef)
	if upstream == nil {
		return nil
	}
	// The value is a slice of a prefix that has to be asked for, or, on a host behind a
	// router, one the router advertises a subnet of (ADR 0023). An upstream that does
	// neither knows of no delegation.
	upstreamSpec := upstream.Spec.(*v1alpha1.InterfaceSpec)
	if (upstreamSpec.DHCPv6 == nil || upstreamSpec.DHCPv6.PrefixDelegation == nil) && upstreamSpec.AdvertisedDelegationOf() == nil {
		v.errorf(resource, field+".interfaceRef",
			"the Interface %q has no prefix-delegation client and declares no ipv6.advertisedDelegation", derived.InterfaceRef)
	}
	return upstreamSpec
}

// --- names that reach the kernel -------------------------------------------------

// MaxLinkNameLength is the longest name the kernel accepts for a link. IFNAMSIZ is 16
// bytes and the last one is the terminator.
const MaxLinkNameLength = 15

// checkLinkNames refuses a name that would become a link the kernel cannot name.
//
// Which kinds put a link on the host is what ResourceKind.IsLink says. An Interface
// carries the kernel name in spec.ifname, and names the bridge members it enslaves the
// same way; a PPPoESession and a DSLiteTunnel are named after the resource, so that the
// firewall sees a stable name across redials.
//
// Without this the name is refused by the kernel partway through an apply, where what
// fails is a link that other resources are written against rather than the name that was
// too long.
func (v *validator) checkLinkNames() {
	for _, resource := range v.order {
		if !resource.Kind.IsLink() {
			continue
		}
		spec, isInterface := resource.Spec.(*v1alpha1.InterfaceSpec)
		if !isInterface {
			v.checkLinkName(resource, "metadata.name", resource.Metadata.Name,
				"the link this puts on the host is named after it, and ")
			continue
		}
		v.checkLinkName(resource, "spec.ifname", spec.Ifname, "")
		if spec.Bridge == nil {
			continue
		}
		for i, member := range spec.Bridge.Members {
			v.checkLinkName(resource, fmt.Sprintf("spec.bridge.members[%d]", i), member, "")
		}
	}
}

func (v *validator) checkLinkName(resource *v1alpha1.Resource, field, name, because string) {
	if len(name) <= MaxLinkNameLength {
		return
	}
	v.errorf(resource, field, "%q is %d characters; %sa link name the kernel takes is at most %d",
		name, len(name), because, MaxLinkNameLength)
}

// --- cross-resource checks -------------------------------------------------------

// checkBridgeMembers refuses an Interface that describes a port of a bridge and also
// carries an address. The addresses belong to the bridge, and so does the name a
// FirewallZone names.
//
// A port may set Wake-on-LAN. The port is the physical NIC, and the bridge above it has
// none, so a host whose LAN is a bridge declares it nowhere else. It goes in the port's
// .link file, which udev applies to the device whether or not it is enslaved (ADR 0020).
func (v *validator) checkBridgeMembers() {
	memberOf := make(map[string]*v1alpha1.Resource)
	for _, resource := range v.byKind[v1alpha1.KindInterface] {
		spec, ok := resource.Spec.(*v1alpha1.InterfaceSpec)
		if !ok || spec.Bridge == nil {
			continue
		}
		for _, member := range spec.Bridge.Members {
			memberOf[member] = resource
		}
	}
	for _, resource := range v.byKind[v1alpha1.KindInterface] {
		spec, ok := resource.Spec.(*v1alpha1.InterfaceSpec)
		if !ok {
			continue
		}
		bridge, isMember := memberOf[spec.Ifname]
		if !isMember {
			continue
		}
		bridgeSpec := bridge.Spec.(*v1alpha1.InterfaceSpec)
		if len(spec.Addresses) > 0 {
			v.errorf(resource, "spec.addresses", "%q is a member of the bridge %q and cannot carry addresses of its own", spec.Ifname, bridgeSpec.Ifname)
		}
	}
}

// isInterfaceIdentifier reports whether a token is the host part of an IPv6 address: an
// IPv6 address whose upper 64 bits, where the advertised prefix goes, are zero, and that
// is not zero altogether. A token with prefix bits set would have them silently replaced.
func isInterfaceIdentifier(token string) bool {
	addr, err := netip.ParseAddr(token)
	if err != nil || !addr.Is6() || addr.Is4In6() || addr.Zone() != "" {
		return false
	}
	bytes := addr.As16()
	var host bool
	for i, b := range bytes {
		if i < 8 && b != 0 {
			return false
		}
		if i >= 8 && b != 0 {
			host = true
		}
	}
	return host
}

// checkDerivationCycles refuses a value derived, directly or through others, from itself.
// The edges are the ones that take a value from another resource rather than merely name
// it: an address sliced out of a delegated prefix, and a tunnel's local address.
func (v *validator) checkDerivationCycles() {
	const (
		unvisited = 0
		onStack   = 1
		done      = 2
	)
	state := make(map[*v1alpha1.Resource]int)
	var stack []*v1alpha1.Resource

	var walk func(resource *v1alpha1.Resource) bool
	walk = func(resource *v1alpha1.Resource) bool {
		if state[resource] == done {
			return false
		}
		state[resource] = onStack
		stack = append(stack, resource)
		defer func() {
			stack = stack[:len(stack)-1]
			state[resource] = done
		}()

		for _, edge := range v.derivationEdges(resource) {
			if state[edge.to] == onStack {
				v.errorf(resource, edge.field, "reference cycle: %s", cyclePath(stack, edge.to))
				return true
			}
			if walk(edge.to) {
				return true
			}
		}
		return false
	}

	for _, resource := range v.order {
		walk(resource)
	}
}

type derivationEdge struct {
	to    *v1alpha1.Resource
	field string
}

func (v *validator) derivationEdges(resource *v1alpha1.Resource) []derivationEdge {
	var edges []derivationEdge
	add := func(name, field string) {
		if target := v.index[v1alpha1.KindInterface][name]; target != nil {
			edges = append(edges, derivationEdge{to: target, field: field})
		}
	}
	switch spec := resource.Spec.(type) {
	case *v1alpha1.InterfaceSpec:
		for i, address := range spec.Addresses {
			if address.FromDelegatedPrefix != nil {
				add(address.FromDelegatedPrefix.InterfaceRef, fmt.Sprintf("spec.addresses[%d].fromDelegatedPrefix.interfaceRef", i))
			}
		}
	case *v1alpha1.DSLiteTunnelSpec:
		if spec.LocalAddressFrom != nil {
			add(spec.LocalAddressFrom.InterfaceRef, "spec.localAddressFrom.interfaceRef")
		}
	}
	return edges
}

func cyclePath(stack []*v1alpha1.Resource, back *v1alpha1.Resource) string {
	start := 0
	for i, resource := range stack {
		if resource == back {
			start = i
			break
		}
	}
	names := make([]string, 0, len(stack)-start+1)
	for _, resource := range stack[start:] {
		names = append(names, resource.Ref())
	}
	return strings.Join(append(names, back.Ref()), " -> ")
}

// The range of TTLs the provider accepts. A duration outside it is refused here rather
// than on every turn by the provider, which would be a configuration that looks right
// and never takes effect.
const (
	minRecordTTL = time.Minute
	maxRecordTTL = 24 * time.Hour
)

func (v *validator) checkDNSRecordSet(resource *v1alpha1.Resource, spec *v1alpha1.DNSRecordSetSpec) {
	if v.required(resource, "spec.provider", spec.Provider != "") && spec.Provider != v1alpha1.ProviderCloudflare {
		v.errorf(resource, "spec.provider",
			"%q is not a provider regied writes to; %q is the only one, and naming it is what keeps this declaration valid on the day there is a second",
			spec.Provider, v1alpha1.ProviderCloudflare)
	}
	hasZone := v.required(resource, "spec.zone", spec.Zone != "")
	// The token is a credential, so the declaration holds its path and nothing else
	// (ADR 0003). A path that leads nowhere is refused here, where it can be said once.
	if v.required(resource, "spec.apiTokenFile", spec.APITokenFile != "") {
		v.checkFile(resource, "spec.apiTokenFile", spec.APITokenFile)
	}
	if !v.required(resource, "spec.records", len(spec.Records) > 0) {
		return
	}
	for i, record := range spec.Records {
		v.checkDNSRecord(resource, spec, record, fmt.Sprintf("spec.records[%d]", i), hasZone)
	}
}

func (v *validator) checkDNSRecord(resource *v1alpha1.Resource, set *v1alpha1.DNSRecordSetSpec, record v1alpha1.DNSRecord, field string, hasZone bool) {
	switch recordType := record.TypeOrDefault(); recordType {
	case v1alpha1.DNSRecordA:
		v.checkUplinkRecord(resource, record, field)
	case v1alpha1.DNSRecordAAAA:
		v.checkDelegatedRecord(resource, record, field)
	default:
		v.errorf(resource, field+".type", "%q is not a record type regied writes; it writes A and AAAA", recordType)
	}

	// A name outside its zone cannot be written there. Saying so needs the zone, and a
	// document that has not got one has already been told; reporting it per name would
	// bury the one problem under a repetition of it.
	if v.required(resource, field+".names", len(record.Names) > 0) && hasZone {
		for i, name := range record.Names {
			if !nameInZone(name, set.Zone) {
				v.errorf(resource, fmt.Sprintf("%s.names[%d]", field, i),
					"%q is not inside the zone %q, so it cannot be written there", name, set.Zone)
			}
		}
	}

	if record.TTL.For == 0 {
		return
	}
	switch {
	case record.ProxiedEnabled():
		v.errorf(resource, field+".ttl",
			"a proxied record's TTL is the provider's to decide, so %s goes nowhere; leave it out", record.TTL)
	case record.TTL.For < minRecordTTL || record.TTL.For > maxRecordTTL:
		v.errorf(resource, field+".ttl",
			"%s is outside what the provider accepts, which is between %s and %s", record.TTL, minRecordTTL, maxRecordTTL)
	}
}

// checkUplinkRecord checks an A record, which follows the IPv4 address an uplink holds
// (ADR 0019).
func (v *validator) checkUplinkRecord(resource *v1alpha1.Resource, record v1alpha1.DNSRecord, field string) {
	if record.Address != nil {
		v.errorf(resource, field+".address",
			"an A record follows an uplink and takes its address from it; address is for an AAAA record")
	}
	if !v.required(resource, field+".egressRef", record.EgressRef != "") {
		return
	}
	uplink := v.resolveUplink(resource, field+".egressRef", record.EgressRef)
	if uplink != nil && uplink.Kind == v1alpha1.KindDSLiteTunnel {
		// The AFTR translates at the far end, so there is no address the outside
		// world could reach — the refusal a PortForward naming the tunnel gets.
		v.errorf(resource, field+".egressRef",
			"nothing can be published through the DSLiteTunnel %q: it is translated at the far end, so there is no address for this record to hold", record.EgressRef)
	}
}

// checkDelegatedRecord checks an AAAA record, which holds an address cut from a prefix
// this host was delegated (ADR 0024).
//
// It does not follow an uplink: an uplink's own IPv6 address is not where the outside
// world reaches a service over IPv6, which is why ADR 0019 refused it. Which interfaces
// a delegation may be cut from is checkDelegationSource's to say, as it is for every
// other value derived from the delegated prefix.
func (v *validator) checkDelegatedRecord(resource *v1alpha1.Resource, record v1alpha1.DNSRecord, field string) {
	if record.EgressRef != "" {
		v.errorf(resource, field+".egressRef",
			"an AAAA record holds an address cut from the delegation, not one an uplink holds; leave egressRef out and write address.fromDelegatedPrefix or address.fromRouterAdvertisement")
	}
	if !v.required(resource, field+".address", record.Address != nil) {
		return
	}
	if advertised := record.Address.FromRouterAdvertisement; advertised != nil {
		v.checkAdvertisedRecord(resource, field+".address.fromRouterAdvertisement", advertised)
		return
	}
	v.checkDerivedAddress(resource, field+".address.fromDelegatedPrefix", record.Address.FromDelegatedPrefix)
}

// checkAdvertisedRecord checks an AAAA record holding the address an interface takes
// from the router advertisement. The token is that address's, so an interface without
// one gives the record nothing to hold (ADR 0024).
func (v *validator) checkAdvertisedRecord(resource *v1alpha1.Resource, field string, advertised *v1alpha1.RecordAdvertisedAddress) {
	if !v.required(resource, field+".interfaceRef", advertised.InterfaceRef != "") {
		return
	}
	upstream := v.resolveInterface(resource, field+".interfaceRef", advertised.InterfaceRef)
	if upstream == nil {
		return
	}
	if upstream.Spec.(*v1alpha1.InterfaceSpec).AdvertisedAddressOf() == nil {
		v.errorf(resource, field+".interfaceRef",
			"the Interface %q takes no address from the router advertisement; give it a fromRouterAdvertisement address, or cut this record from the delegation with fromDelegatedPrefix",
			advertised.InterfaceRef)
	}
}

// nameInZone is whether a name can be written in a zone: it is the zone, or it sits under
// it. The dot matters — notexample.com ends in the text of example.com and is a different
// zone.
func nameInZone(name, zone string) bool {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	zone = strings.TrimSuffix(strings.ToLower(zone), ".")
	return name == zone || strings.HasSuffix(name, "."+zone)
}

// checkDuplicateDNSRecords refuses one record at the provider being declared twice,
// whether by one resource or by two.
//
// The pair that identifies a record is its name and its type, so two entries agreeing on
// both are two declarations of one thing. Which of them the record would end up holding
// is decided by the order the turn happens to write them in, which is written nowhere.
func (v *validator) checkDuplicateDNSRecords() {
	type origin struct {
		resource *v1alpha1.Resource
		field    string
	}
	seen := make(map[string]origin)
	for _, resource := range v.byKind[v1alpha1.KindDNSRecordSet] {
		spec, ok := resource.Spec.(*v1alpha1.DNSRecordSetSpec)
		if !ok {
			continue
		}
		for i, record := range spec.Records {
			for j, name := range record.Names {
				field := fmt.Sprintf("spec.records[%d].names[%d]", i, j)
				key := string(record.TypeOrDefault()) + " " + strings.TrimSuffix(strings.ToLower(name), ".")
				first, taken := seen[key]
				if !taken {
					seen[key] = origin{resource: resource, field: field}
					continue
				}
				where := first.resource.Ref() + " at " + first.field
				if first.resource == resource {
					where = first.field
				}
				v.errorf(resource, field,
					"the %s record for %q is already declared by %s; which of the two it would hold is written nowhere",
					record.TypeOrDefault(), name, where)
			}
		}
	}
}

// --- reference resolution --------------------------------------------------------

func (v *validator) resolveInterface(resource *v1alpha1.Resource, field, name string) *v1alpha1.Resource {
	return v.resolve(resource, field, name, []v1alpha1.ResourceKind{v1alpha1.KindInterface}, "an Interface")
}

func (v *validator) resolveZone(resource *v1alpha1.Resource, field, name string) *v1alpha1.Resource {
	return v.resolve(resource, field, name, []v1alpha1.ResourceKind{v1alpha1.KindFirewallZone}, "a FirewallZone")
}

func (v *validator) resolveUplink(resource *v1alpha1.Resource, field, name string) *v1alpha1.Resource {
	return v.resolve(resource, field, name,
		[]v1alpha1.ResourceKind{v1alpha1.KindPPPoESession, v1alpha1.KindDSLiteTunnel}, "an uplink")
}

func (v *validator) resolveLink(resource *v1alpha1.Resource, field, name string) *v1alpha1.Resource {
	return v.resolve(resource, field, name,
		[]v1alpha1.ResourceKind{v1alpha1.KindInterface, v1alpha1.KindPPPoESession, v1alpha1.KindDSLiteTunnel, v1alpha1.KindWireGuardTunnel}, "a link")
}

// resolveAddressSet resolves a set and checks that it holds the family of the rule that
// names it. A rule with no family covers both, and any set suits it.
func (v *validator) resolveAddressSet(resource *v1alpha1.Resource, field, name string, family v1alpha1.Family) *v1alpha1.Resource {
	set := v.resolve(resource, field, name, []v1alpha1.ResourceKind{v1alpha1.KindIPAddressSet}, "an IPAddressSet")
	if set == nil || family == "" {
		return set
	}
	setSpec, ok := set.Spec.(*v1alpha1.IPAddressSetSpec)
	if ok && setSpec.Family != "" && setSpec.Family != family {
		v.errorf(resource, field, "the IPAddressSet %q is %s, but the rule is %s", name, setSpec.Family, family)
	}
	return set
}

// resolve finds a resource of one of the allowed kinds. A name that exists under another
// kind is reported as the wrong kind rather than as missing, because "no Interface named
// lan" is unhelpful when there is a FirewallZone called lan two screens up.
func (v *validator) resolve(resource *v1alpha1.Resource, field, name string, allowed []v1alpha1.ResourceKind, category string) *v1alpha1.Resource {
	for _, kind := range allowed {
		if found := v.index[kind][name]; found != nil {
			return found
		}
	}
	for _, kind := range v1alpha1.Kinds {
		if found := v.index[kind][name]; found != nil {
			v.errorf(resource, field, "%q is %s %s, not %s", name, article(string(kind)), kind, category)
			return nil
		}
	}
	v.errorf(resource, field, "no %s named %q", joinKinds(allowed), name)
	return nil
}

func joinKinds(kinds []v1alpha1.ResourceKind) string {
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind)
	}
	switch len(names) {
	case 1:
		return names[0]
	default:
		return strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
	}
}

func article(word string) string {
	if word == "" {
		return "a"
	}
	if strings.ContainsRune("AEIOU", rune(word[0])) {
		return "an"
	}
	return "a"
}

// --- small helpers ---------------------------------------------------------------

func (v *validator) required(resource *v1alpha1.Resource, field string, present bool) bool {
	if !present {
		v.errorf(resource, field, "required")
	}
	return present
}

// exactlyOne checks a pair of fields where the schema says one of them has to be written.
// Both halves are checked separately: a document with neither is the one that is easy to
// write by accident.
func (v *validator) exactlyOne(resource *v1alpha1.Resource, first, second string, hasFirst, hasSecond bool) bool {
	switch {
	case hasFirst && hasSecond:
		v.errorf(resource, "spec", "exactly one of %s and %s is required; both are set", first, second)
	case !hasFirst && !hasSecond:
		v.errorf(resource, "spec", "exactly one of %s and %s is required; neither is set", first, second)
	default:
		return true
	}
	return false
}

// exclusive checks a pair where neither is required but both together are meaningless.
func (v *validator) exclusive(resource *v1alpha1.Resource, field, first, second string, hasFirst, hasSecond bool) {
	if hasFirst && hasSecond {
		v.errorf(resource, field, "%s and %s cannot both be set", first, second)
	}
}

func (v *validator) checkFile(resource *v1alpha1.Resource, field, path string) {
	if err := v.files.CheckSecretFile(path); err != nil {
		v.errorf(resource, field, "%s: %v", path, err)
	}
}

func (v *validator) errorf(resource *v1alpha1.Resource, field, format string, args ...any) {
	v.report(SeverityError, resource, field, format, args...)
}

func (v *validator) warnf(resource *v1alpha1.Resource, field, format string, args ...any) {
	v.report(SeverityWarning, resource, field, format, args...)
}

func (v *validator) report(severity Severity, resource *v1alpha1.Resource, field, format string, args ...any) {
	problem := Problem{Severity: severity, Field: field, Message: fmt.Sprintf(format, args...)}
	if resource != nil {
		problem.Resource, problem.Line = resource.Ref(), resource.Line
	}
	v.problems = append(v.problems, problem)
}

func familyOf(address netip.Addr) v1alpha1.Family {
	if address.Is4() {
		return v1alpha1.FamilyIPv4
	}
	return v1alpha1.FamilyIPv6
}
