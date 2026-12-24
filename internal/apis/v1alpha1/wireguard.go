package v1alpha1

// WireGuardTunnelSpec is a responder, not an uplink (ADR 0027).
type WireGuardTunnelSpec struct {
	ListenPort     int             `yaml:"listenPort"`
	PrivateKeyFile string          `yaml:"privateKeyFile"`
	EgressRef      string          `yaml:"egressRef"`
	MTU            int             `yaml:"mtu"`
	Addresses      []Prefix        `yaml:"addresses"`
	Peers          []WireGuardPeer `yaml:"peers"`
}

func (*WireGuardTunnelSpec) ResourceKind() ResourceKind { return KindWireGuardTunnel }

type WireGuardPeer struct {
	Name       string   `yaml:"name"`
	PublicKey  string   `yaml:"publicKey"`
	AllowedIPs []Prefix `yaml:"allowedIPs"`
}
