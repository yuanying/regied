# ADR 0027: Terminate client-initiated WireGuard and select its return uplink

- Date: 2026-12-24
- Status: Accepted

## Context

In the two-uplink configuration DS-Lite wins the IPv4 default route but PPPoE
accepts inbound connections. We need to terminate a VPN for remote access to the LAN.
The port forward mark covers only connections whose destination was translated,
not replies from this host. When a client returns to the LAN, the same endpoint
must answer it over the LAN instead.

## Decision

Make the WireGuard responder a networkd link that zones and DNS can name, not
an uplink. Peers belong to the link. Admit only declared public keys and disjoint
source ranges. Removing a peer or link must revoke access. Open neither input nor
forwarding automatically. Pass the external private key only to networkd, never
display it, and reject an apply with an invalid key.

When an uplink is named, mark outer packets at the socket and share the IPv4
port forward mark and table for that uplink. Prefer non-default routes in main
for the same mark so clients on the LAN remain reachable. Restoring a connection
mark at output would lose the uplink when tracking expires: sending first after
that could move the peer's endpoint to the other uplink.

### Not decided here

Client configuration belongs to the client administrator. The FirewallPolicy
owner decides which traffic to admit.

## Consequences

Reusing a pair requires no new numbers. Specific main routes also win for forwarded
replies sharing it. Connected routes suffice at the cost of excluding site-to-site
VPNs. During PPPoE redial the table can lose its default and traffic can still
fall through to main. This is not failover.

## Related ADRs

- [ADR 0002: The shape of the configuration schema](0002-configuration-schema.md)
- [ADR 0012: What regied writes into /etc/systemd/network](0012-networkd-rendering.md)
- [ADR 0020: Put a port forward's reply back on the uplink it arrived on](0020-port-forward-reply-on-arrival-uplink.md)

## References

- `config/example.yaml` — PPPoESession, DSLiteTunnel (2026-12-24)
- `internal/config/derive.go` — deriveForwardReturns (2026-12-24)
- `internal/render/nftables/render.go` — prerouting_mark (2026-12-24)
