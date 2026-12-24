package config

import (
	"encoding/base64"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strings"

	"github.com/yuanying/regied/internal/apis/v1alpha1"
)

// WireGuardKey validates again at use time: a file may have changed since
// validation. Never include its contents in an error, even on malformed input.
func WireGuardKey(data []byte) (string, bool) {
	key := strings.TrimSpace(string(data))
	return key, validKey(key)
}

func validKey(key string) bool {
	if len(key) != 44 {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	return err == nil && len(raw) == 32 && [32]byte(raw) != [32]byte{}
}

// Offline renderers check names alone. On the target host validate the key
// without returning it to the validator.
func (OSFiles) CheckWireGuardKey(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return ErrSecretFileUnreadable
	}
	if _, ok := WireGuardKey(data); !ok {
		return fmt.Errorf("expected a base64-encoded 32-byte WireGuard key")
	}
	return nil
}

// WireGuard binds UDP on the host, not on the chosen uplink. A forward
// on that uplink also wins before a datagram can reach the socket.
func (v *validator) checkWireGuardListeners(forwards []*v1alpha1.Resource) {
	listeners := make(map[int]*v1alpha1.Resource)
	for _, resource := range v.byKind[v1alpha1.KindWireGuardTunnel] {
		s, ok := resource.Spec.(*v1alpha1.WireGuardTunnelSpec)
		if !ok || s.ListenPort < 1 || s.ListenPort > 65535 {
			continue
		}
		if other := listeners[s.ListenPort]; other != nil {
			v.errorf(resource, "spec.listenPort", "%s already listens on UDP port %d", other.Ref(), s.ListenPort)
		} else {
			listeners[s.ListenPort] = resource
		}
		if s.EgressRef == "" {
			continue
		}
		for _, forward := range forwards {
			f := forward.Spec.(*v1alpha1.PortForwardSpec)
			if f.EgressRef != s.EgressRef || f.Protocol.Name != "udp" || !f.Target.Address.Is4() {
				continue
			}
			ports := f.Ports()
			if int(ports.From) <= s.ListenPort && s.ListenPort <= int(ports.To) {
				v.errorf(resource, "spec.listenPort", "%s redirects IPv4 UDP port %d on %s before it reaches WireGuard", forward.Ref(), s.ListenPort, s.EgressRef)
			}
		}
	}
}

var tunnelName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func (v *validator) checkWireGuard(r *v1alpha1.Resource, s *v1alpha1.WireGuardTunnelSpec) {
	if !tunnelName.MatchString(r.Metadata.Name) {
		v.errorf(r, "metadata.name", "not a safe tunnel link name")
	}
	if s.ListenPort < 1 || s.ListenPort > 65535 {
		v.errorf(r, "spec.listenPort", "expected a UDP port from 1 to 65535")
	}
	if v.required(r, "spec.privateKeyFile", s.PrivateKeyFile != "") {
		if err := v.files.CheckSecretFile(s.PrivateKeyFile); err != nil {
			v.errorf(r, "spec.privateKeyFile", "%v", err)
		} else if checker, ok := v.files.(interface{ CheckWireGuardKey(string) error }); ok {
			if err := checker.CheckWireGuardKey(s.PrivateKeyFile); err != nil {
				v.errorf(r, "spec.privateKeyFile", "%v", err)
			}
		}
	}
	mtu := s.MTU
	if mtu == 0 {
		mtu = 1420
	}
	if s.EgressRef != "" {
		uplink := v.resolveUplink(r, "spec.egressRef", s.EgressRef)
		if uplink != nil {
			if p, ok := uplink.Spec.(*v1alpha1.PPPoESessionSpec); !ok {
				v.errorf(r, "spec.egressRef", "a DSLiteTunnel cannot accept inbound traffic")
			} else if s.MTU == 0 {
				mtu = p.MTUOrDefault() - 80
			}
		}
		if v.document.Spec.Global.SourceValidationEnabled() {
			v.errorf(r, "spec.egressRef", "requires spec.global.sourceValidation off for asymmetric routing")
		}
	}
	v.required(r, "spec.addresses", len(s.Addresses) > 0)
	minMTU := 68
	for _, addr := range s.Addresses {
		if addr.Addr().Is6() {
			minMTU = 1280
		}
	}
	if mtu < minMTU || mtu > 65535 {
		v.errorf(r, "spec.mtu", "expected an MTU between %d and 65535", minMTU)
	}
	names, keys := map[string]bool{}, map[string]bool{}
	ranges := map[netip.Prefix]int{}
	for i, peer := range s.Peers {
		field := fmt.Sprintf("spec.peers[%d]", i)
		if peer.Name == "" || names[peer.Name] {
			v.errorf(r, field+".name", "expected a unique peer name")
		}
		names[peer.Name] = true
		if !validKey(peer.PublicKey) || keys[peer.PublicKey] {
			v.errorf(r, field+".publicKey", "expected a unique base64-encoded 32-byte key")
		}
		keys[peer.PublicKey] = true
		v.required(r, field+".allowedIPs", len(peer.AllowedIPs) > 0)
		for j, ip := range peer.AllowedIPs {
			path := fmt.Sprintf("%s.allowedIPs[%d]", field, j)
			prefix := ip.Masked()
			connected := false
			for _, addr := range s.Addresses {
				if prefix.Contains(addr.Addr()) {
					v.errorf(r, path, "contains a tunnel address")
				}
				if addr.Contains(prefix.Addr()) && addr.Bits() <= prefix.Bits() {
					connected = true
				}
			}
			if !connected {
				v.errorf(r, path, "outside the tunnel networks")
			}
			for other, owner := range ranges {
				if owner != i && other.Overlaps(prefix) {
					v.errorf(r, path, "overlaps peer %q", s.Peers[owner].Name)
				}
			}
			ranges[prefix] = i
		}
	}
}
