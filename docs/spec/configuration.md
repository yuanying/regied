# Configuration format

The schema of regied's configuration file. The reasoning behind its shape is in
[ADR 0002](../adr/0002-configuration-schema.md); the per-kind field tables are in
[`kinds.md`](kinds.md); a worked example is [`config/example.yaml`](../../config/example.yaml), and
[`config/example-downstream.yaml`](../../config/example-downstream.yaml) is a host behind it.

日本語版は [docs/ja/spec/configuration.md](../ja/spec/configuration.md) にあります。

> **Status: the schema is settled in shape, not in detail.** The kinds and the division
> of responsibility below are decided. Individual field names may still move before the
> first release, and `v1alpha1` says so.

## The document

One YAML document per host.

| Field | Required | Value |
|---|---|---|
| `apiVersion` | yes | `net.unstable.cloud/v1alpha1` |
| `kind` | yes | `NetworkConfig` |
| `metadata.name` | yes | A name for this host's configuration. Not the hostname |
| `spec.global` | no | Host-wide switches. See below |
| `spec.resources` | yes | The list of resources |

The apiGroup does not contain the project's name on purpose. Renaming the binary must not
invalidate a configuration file.

The document kind carries no role either. A host that only has a firewall writes the same
`NetworkConfig` as a host terminating two uplinks; what a host does is expressed by which
resources it lists, not by the name of the document. No resource kind is mandatory, and
`router` and `firewall` are not part of the type system
([ADR 0009](../adr/0009-ownership-boundary.md)).

Each entry of `spec.resources` has:

| Field | Required | Value |
|---|---|---|
| `kind` | yes | One of the thirteen kinds in [`kinds.md`](kinds.md) |
| `metadata.name` | yes | Unique within the kind. Referred to by other resources |
| `spec` | yes | Kind-specific |

Order in the list does not matter. Where evaluation order matters — policy routing, and
rules within a firewall policy — it is expressed by an explicit `priority` field or by
the order of the inner list, never by the order of `spec.resources`.

## References between resources

A resource refers to another by a field named `<kind in lower camel case>Ref` whose value
is the other resource's `metadata.name`. The kind is fixed by the field, so it is not
repeated in the value.

| Field | Points at |
|---|---|
| `interfaceRef`, `underlayRef` | an `Interface` |
| `egressRef` | an uplink: a `PPPoESession` or a `DSLiteTunnel` |
| `linkRefs` | a list of link resources: `Interface`, `PPPoESession`, `DSLiteTunnel`, `WireGuardTunnel` |
| `from`, `to` | a `FirewallZone`, or the reserved name `self` |
| `addressSetRefs` | a list of `IPAddressSet` |

Two collective terms are used throughout. A **link resource** is any kind that puts a
link on the host — `Interface`, `PPPoESession`, `DSLiteTunnel`, `WireGuardTunnel`.
An **uplink** is a `PPPoESession` or a `DSLiteTunnel`: a link resource that leads
outward, and therefore one that NAT and policy routing can point at.

A reference to a resource that does not exist is a validation error. So is a reference
cycle.

## Host-wide switches: `spec.global`

These are kernel settings and one firewall-wide behaviour. They are not resources: there
is exactly one of each per host, and nothing refers to them.

| Field | Default | Effect | Backend |
|---|---|---|---|
| `ipForwarding` | `false` | Forward IPv4 and IPv6 between interfaces | kernel |
| `synCookies` | `true` | SYN flood mitigation | kernel |
| `logMartians` | `false` | Log packets with impossible source addresses | kernel |
| `sendRedirects` | `false` | Send ICMP redirects | kernel |
| `receiveRedirects` | `false` | Accept ICMP redirects | kernel |
| `sourceValidation` | `false` | Reverse path filtering | kernel |
| `mssClamp` | `auto` | Clamp TCP MSS on paths whose MTU is below the local segment's | nftables |

Two of these deserve a note.

**`sourceValidation` defaults to off.** Policy routing makes return paths asymmetric by
design: a reply arrives on the interface the routing table would not have chosen. Strict
reverse path filtering drops exactly that traffic. Turning it on is only safe on a host
without an `EgressRoutePolicy` or a `WireGuardTunnel` with `egressRef`. regied rejects
both combinations. The value is written to
`all`, to `default`, and to every link the configuration names that is on the host at the
time, because the kernel applies the larger of `all` and the link's own setting.

**`mssClamp: auto`** clamps on every path whose MTU is lower than the segment the traffic
came from, rather than on one named interface type. A tunnel needs it as much as a PPPoE
link does. `off` disables it; a number sets a fixed value on every such path.

Kernel settings are applied at apply time and are recorded so that a failed apply can put
them back. regied does **not** write them into `/etc/sysctl.d/`. A value there would be
applied at boot, which would enable forwarding before the firewall exists.

## What lands where

| Area | Kinds | Backend |
|---|---|---|
| Links, addresses, MTU, bridges | `Interface` | systemd-networkd |
| Static routes | `Interface` | systemd-networkd |
| Prefix delegation, router advertisement | `Interface` | systemd-networkd |
| IPv4-over-IPv6 tunnel | `DSLiteTunnel` | systemd-networkd |
| WireGuard responder | `WireGuardTunnel` | systemd-networkd |
| Routing policy rule and its table | `EgressRoutePolicy` | systemd-networkd |
| PPPoE session | `PPPoESession` | pppd |
| The address a session dials with, into the firewall's uplink set | `PPPoESession` | pppd's ip-up and ip-down hooks |
| Soliciting the delegation again when a session comes back from another concentrator | `PPPoESession`, with the `Interface` it runs over | pppd's ip-up hook |
| Address handout, DNS | `DHCPServer`, `DNSForwarder` | dnsmasq |
| The host's own resolver, when `listenOn` names `loopback` | `DNSForwarder` | systemd-networkd, read by systemd-resolved |
| Firewall, NAT, policy-routing match | `FirewallZone`, `FirewallPolicy`, `IPAddressSet`, `SourceNAT`, `PortForward`, `EgressRoutePolicy` | nftables |
| DNS records holding an uplink's address, or an address inside the delegation | `DNSRecordSet` | the provider's HTTP API |
| Kernel switches | `spec.global` | kernel |

regied writes networkd files into `/etc/systemd/network/` under its own prefix, builds
one dnsmasq configuration out of every `DHCPServer` and `DNSForwarder`, and rebuilds only
its own nftables table. A host that declares a `PPPoESession` also gets two scripts,
`/etc/ppp/ip-up.d/regied-uplink-set` and `/etc/ppp/ip-down.d/regied-uplink-set`: the
ruleset holds no uplink address, and these are what put the address a session dialled
with into the set the hairpin rules match on
([ADR 0015](../adr/0015-uplink-addresses-in-sets.md)). They are reclaimed when the last
session goes. When a session runs over the interface whose DHCPv6 client asks for the
delegated prefix, the ip-up hook also asks networkd to reconfigure that interface, and so
to solicit again, when the session comes up from an access concentrator other than the one
it last came up from. It keeps that concentrator's MAC address in
`/run/regied/ppp/<session>.concentrator`, which is the hook's memory and not
configuration: `/run` is emptied at boot, and the first session after it is only recorded
([ADR 0025](../adr/0025-resolicit-after-the-pppoe-session-returns.md)). Every one of these directories is shared with the distribution, so what
regied puts there carries its name and its ownership marker; it never flushes the ruleset
and never rewrites a file it did not create
([ADR 0009](../adr/0009-ownership-boundary.md)).

Three more files are regied's own, under its state directory. Nothing outside regied reads
them, and none of them is configuration anybody writes.

| File | What it is |
|---|---|
| The accepted declaration | The declaration this host converges toward, as submitted. It is the one thing that has to survive a reboot |
| The report of the last turn | Where the last turn left the host. Diagnosis, not a second declaration: nothing converges toward it |
| The installed ruleset | The nftables text last installed, which is what the next turn compares against |

The accepted declaration holds no credential, and cannot: no field in this schema can hold
one ([ADR 0003](../adr/0003-secrets-out-of-configuration.md)). Its revision is the digest
of its bytes, so anyone holding a copy of the file can compute the same value without
regied.

## How a declaration reaches the host

> **This section describes the submission path implemented by
> [ADR 0017](../adr/0017-submission-through-the-resident-process.md).**

**The file on disk is not what the host converges toward.** `regied apply` reads it and
sends it to the resident process, which validates it, stages it, and once it has validated
and staged writes it down as the declaration this host accepted. From that moment the
record is the declaration in effect, and everything that converges reads the record rather
than the file ([ADR 0016](../adr/0016-converging-on-the-accepted-declaration.md)). The
resident process is the only thing that writes the host
([ADR 0017](../adr/0017-submission-through-the-resident-process.md)).

| Command | Reads | Does |
|---|---|---|
| `regied render` | the configuration file, and nothing of any host | prints what the configuration means |
| `regied apply` | the configuration file | sends the declaration to the resident process, which records it and runs a turn toward it; prints where the turn left the host. Refused when the resident process is not running |
| `regied apply --confirm duration` | the configuration file | sends the declaration as a trial with a deadline; the accepted declaration is not replaced |
| `regied apply --dry-run` | the configuration file and this host | prints what applying it would change, and changes nothing. Needs no resident process |
| `regied serve [-resync duration] [-control path]` | the record and this host | the resident process: accepts submissions and trials on the control socket, converges on resync (one minute by default) and address events, and holds confirmation trials |
| `regied confirm` | the local control socket | writes the active trial to the accepted declaration and reports its revision and last turn state |
| `regied cancel` | the local control socket | drops the active trial and immediately runs a submitted turn toward the accepted declaration |

`regied apply` is the only thing that reads the configuration file. It and `regied render`
read `/etc/regied/config.yaml` unless `--config` names another path. `serve` has no
configuration-file flag; it reads the record and what a client sends it, and netlink
events only bring a full comparison forward. That keeps an unfinished edit from becoming
the host's configuration: nothing that runs on its own can reach the file at all.

A submission waits for its turn and prints the same account the resident process writes
to the report: the revision, the state, what changed by phase, what is being waited on,
and what failed and where. The turn belongs to the resident process, not to the
connection: an `apply` that is interrupted, or whose ssh session drops, leaves a turn that
finishes and a report that says how it ended.

The record is what was **asked for**, not what last worked. A submission whose commands
fail leaves the new declaration in the record; the host is wherever the failure left it,
and the report says so. Going back to an earlier declaration is applying an earlier file,
which is an ordinary submission. The recorded declaration is itself such a file.

The control socket defaults to `/run/regied/control.sock`. It belongs to root: reaching it
is the capability of reconfiguring the host, and the package gives it to nobody else. It
accepts exactly four messages: submit a declaration, start or replace a trial, confirm it,
and cancel it. It is the path a declaration takes to the host and not a read API: it
answers only about the turn a message caused, and carries no status, report, dry-run,
render, reload, or resource operation.

While a trial is active, every resident-loop turn uses the trial as its spec. Expiry and
cancel use the same path: discard the in-memory trial and run a submitted turn toward the
accepted declaration immediately. Stopping or restarting the daemon discards the trial;
the durable declaration was never replaced, so the next turn moves in the safe direction.
A plain `apply` during a trial replaces the accepted declaration and ends the trial at
once. The last-turn report marks an active trial with its revision and deadline because
this is useful diagnosis, but it remains diagnosis and never becomes a second spec.

There is one unit, `regied.service`, and the resident process's first turn after any start
is what puts the ruleset and everything else back after a reboot. That turn is an
unattended one: on a host that has just booted nothing is up, so the limits on an
unattended turn bind nothing, and on a host that was merely restarted they keep a restart
of the daemon from restarting a session. Stopping the daemon stops convergence and
changes nothing on the host; disabling it also gives up the convergence at boot.

## Where a turn ends

Every turn ends in one of three states and says which.

| State | Meaning |
|---|---|
| `converged` | The host holds the whole declaration. Nothing was left out and nothing is being retried |
| `waiting` | Everything that could be done was done, and something was left out for want of a value that exists only at apply time. What it waits for is named |
| `failing` | Something was tried and did not work, or the record is not one this version of regied accepts. What failed is named |

Exit status follows the state: `failing` is non-zero, `waiting` and `converged` are zero.
Waiting is the ordinary state of a host that has just booted, not a defect of the
submission.

**What a turn leaves out is the whole artifact that depends on the missing value**, never a
smaller version of it, and what an earlier turn wrote is left alone rather than reclaimed.
A `DSLiteTunnel` whose `aftrHost` has not resolved yet gets neither of its files; an
`Interface` whose `duidFile` could not be read gets none of its own. A prefix delegation
written without its DUID is not a smaller version of the one declared — it is one under
which the delegated prefix silently changes — so it is not written at all.

A credential is the exception and stops the turn before anything runs. Bringing an uplink
up without authentication is not a degraded success, and there is no smaller version of a
credentials file to write. The API token is not in that class: it is read by the one step
that uses it, and a token that cannot be read leaves that record *failing* rather than
stopping a turn that has a firewall to put back.

A DNS record is the one thing whose failure does not stop a turn at all. It is written
last, from an address the kernel already holds, and nothing else in the turn depends on
it, so a provider that is unreachable leaves that record failing under a backoff of its
own and the rest of the turn finishes
([ADR 0019](../adr/0019-uplink-address-in-dns-records.md)).

Two hosts are left exactly as they are, and told so: one that has never accepted a
declaration, and one whose record this version of regied no longer accepts. Converging on
nothing would take the firewall off a running router over a missing file, and converging
on a declaration only half understood is worse than not converging.

## Secrets

No field in this schema holds a secret. Credentials are named by the path of a file that
contains them, and that file lives outside the configuration
([ADR 0003](../adr/0003-secrets-out-of-configuration.md)). The PPPoE user ID counts as a
credential, and so does a `DNSRecordSet`'s API token. A referenced file that is missing or
unreadable is a validation error.

A credential is read by the turn that needs it and dropped. The PPPoE files are read on
every turn, because the session's options file is rendered from them; the API token is
read only on a turn that writes a record, so a host whose records are all where they
should be reads no token at all, and a dry run never reads one.

Each turn also reads the `WireGuardTunnel` private key. Its `50-regied-<name>.key`
copy in the networkd directory is secret. Even a key-only change rewrites the
`.netdev`. On removal, regied deletes the link, reclaims the key, then reloads
networkd so a renamed link can bind the same port.

An unattended turn leaves a running tunnel in place and reports `failing`. If an
apply failed during removal, or the daemon restarted before a trial was confirmed
and left a tunnel behind, run `regied apply` again to revoke access. This limit
does not apply to removing a peer: a file update and reload suffice, even on an
unattended turn.

## Derived values

Some things the operator would otherwise have to keep consistent by hand are derived.

| Derived | From | Can be pinned |
|---|---|---|
| Routing table number | an `EgressRoutePolicy` | yes, `spec.table` |
| Firewall mark | an `EgressRoutePolicy` | yes, `spec.mark` |
| The default route inside a policy's table | the policy's `egressRef` | no |
| The routing policy rule mapping mark to table | the policy | no |
| The firewall opening for a port forward | `PortForward` | yes, `spec.openFirewall: false` |
| A table and mark per return uplink and family (IPv4 for WireGuard); for WireGuard, first consult non-default routes in main | `PortForward`, `WireGuardTunnel` with `egressRef` | no |
| The default route in that table and the rule selecting it by mark | Both kinds above | no |
| Save the mark on a forwarded connection and restore it on the reply | `PortForward` | no |
| The stateful accept and invalid drop at the top of a policy | `FirewallPolicy` | yes, `spec.stateful: false` |

Derived numbers are visible in `regied render`. Nothing outside regied should depend on
them; they are an implementation detail of how a match becomes a route.

Table numbers are allocated from 100 upward and marks from 0x100 upward. Allocation runs
in the order the policies are evaluated in — by family, then by priority — and not in the
order the document happens to list them, so moving a resource within the file changes no
number and an apply that changed nothing changes nothing. A pinned value is left where it
was put and the allocation works around it. The tables the kernel keeps for itself, `main`,
`local` and `default`, are refused as pins. After the policies come the uplinks used for
port forward or WireGuard replies, by family and then by name; their table and mark cannot be
pinned ([ADR 0020](../adr/0020-port-forward-reply-on-arrival-uplink.md)).

Those two starting points are where the allocation begins, not a promise about what any
particular policy gets. The sentence above still holds.

## How the pieces fit for a two-uplink host

The configuration expresses a decision about traffic, and the decision reaches the kernel
in two halves.

1. `EgressRoutePolicy` describes *which traffic* — source ranges, and destinations that
   must be excluded. That half is a match, and it becomes an nftables rule that sets a
   mark.
2. The same resource names *which uplink*. That half becomes a routing table containing a
   default route to that uplink, and a routing policy rule selecting the table by mark.

The chain that sets the mark runs **after** nat prerouting. That ordering is what makes
hairpin work: a LAN host connecting to a published service through the uplink's global
address has already had its destination rewritten to the internal address by the time the
mark is considered, so it matches the policy's local-destination exclusion and is routed
locally. The uplink's global address never has to be written down, which is why no field
in this schema accepts one — `PortForward` and `SourceNAT` take an `egressRef`.

3. A `PortForward` adds the third piece: the reply to a connection that arrived on an
   uplink leaves by that uplink. The first packet a forward readdresses has the uplink's
   mark saved on the connection, and a packet in the reply direction has it restored
   before any policy is consulted, so a policy that would send the target's own traffic
   out the other uplink does not touch the reply. The uplink gets a table and a mark of
   its own for this, derived like a policy's
   ([ADR 0020](../adr/0020-port-forward-reply-on-arrival-uplink.md)).

## Validation

This is what a submission checks, before anything is recorded or run. A turn over the
record checks the same things except for the files the declaration names: those are read
by the turn itself, and what happens when one cannot be read is above. A file that has
gone missing since must not look like a declaration this version of regied refuses.

Beyond references resolving and required fields being present, regied rejects:

- `sourceValidation: true` together with any `EgressRoutePolicy` or a `WireGuardTunnel` with `egressRef`
- two `EgressRoutePolicy` resources with the same `priority` and the same family
- two `FirewallPolicy` resources with the same `from` and `to`
- an `Interface` whose `ifname` appears in another interface's `bridge.members` and
  that also carries an address
- a value derived from a delegated prefix — an interface's address, a route's
  destination or next hop, an address set's entry, a DNS record's address — whose upstream
  interface has no prefix-delegation client and declares no `ipv6.advertisedDelegation`
- an interface's address derived through an interface declaring
  `ipv6.advertisedDelegation` without a `token`
- an `ipv6.advertisedDelegation` whose `prefixLength` is not between 1 and 64, on an
  interface that holds no `fromRouterAdvertisement` address, or on one that also runs a
  prefix-delegation client
- a derived route destination or address set network that carries a `token`, and a
  derived next hop or address set address that does not, or whose `token` is not an
  interface identifier
- a derived entry in an `ipv4` `IPAddressSet`
- a derived route on a `PPPoESession` or a `DSLiteTunnel`
- a `PortForward` or `SourceNAT` whose `egressRef` names a `DSLiteTunnel`, which
  translates at the far end and cannot publish anything inbound
- a `PortForward` whose target covers a different number of ports from the range it
  listens on
- a `PortForward` whose `protocol` is anything other than `tcp` or `udp` written by name
- an `EgressRoutePolicy` whose `sourceRanges` holds a bare address rather than a CIDR or
  an inclusive range
- a `DSLiteTunnel` carrying both `aftrHost` and `aftrAddress`
- a `DSLiteTunnel` carrying neither
- a `WireGuardTunnel` whose `listenPort` falls outside 1–65535 or duplicates another
  tunnel's port
- a `WireGuardTunnel` whose `egressRef` names a `DSLiteTunnel` or an uplink with an
  IPv4 UDP `PortForward` covering the listening port
- a WireGuard private or peer public key that is not a nonzero 32-byte key in base64
- duplicate peer names or public keys within a tunnel
- an empty `allowedIPs` list or a range outside the tunnel networks, containing a
  tunnel address or overlapping another peer's range
- a name that becomes a link on the host and is longer than 15 characters, which is all
  the kernel holds: an `Interface`'s `ifname` and its `bridge.members`, and the
  `metadata.name` of a `PPPoESession`, `DSLiteTunnel` or `WireGuardTunnel`
- a second `DNSForwarder`. One dnsmasq serves the host, and it has one cache and one set
  of upstreams
- a `FirewallZone` named `self`
- a `FirewallPolicy` whose `from` is `self`
- a `DNSRecordSet` whose `provider` is anything other than `cloudflare`, which is the one
  provider there is an implementation for
- a `DNSRecordSet` record whose `type` is anything other than `A` or `AAAA`
- a `DNSRecordSet` `A` record without an `egressRef`, or carrying an `address`
- a `DNSRecordSet` `AAAA` record carrying an `egressRef`, or without an `address`, or with
  an address written out rather than derived. An `AAAA` record holds an address inside the
  delegation, cut from it with a `token`; a literal one is a record regied would have
  nothing to keep up to date
- a `DNSRecordSet` `AAAA` record whose `address` names both `fromDelegatedPrefix` and
  `fromRouterAdvertisement`, or whose `fromRouterAdvertisement.interfaceRef` names an
  interface holding no `fromRouterAdvertisement` address. The token is that address's,
  and without one there is nothing to take from the advertisement
- a `DNSRecordSet` record whose `egressRef` names a `DSLiteTunnel`, which publishes
  nothing and therefore has no address for a record to hold
- a `DNSRecordSet` record naming a name that is not inside the resource's `zone`
- two `DNSRecordSet` entries asking for the same name and type, whether in one resource or
  two: which of them the record would hold is written nowhere
- a `DNSRecordSet` record whose `ttl` is a duration below one minute or above
  twenty-four hours, or a duration at all on a record with `proxied: true`, whose TTL
  belongs to the provider
- a secret file that is missing, unreadable, or empty

It warns, and continues, about:

- an `Interface` carrying `dhcpv6.prefixDelegation` with no `duidFile`. A line being
  brought up for the first time has no DUID to carry over, which is a legitimate
  configuration. A host replacing one that already holds a delegation and omitting it
  will quietly be delegated a different prefix.
- a `DHCPServer` with an `ipv6` block whose interface does not advertise
  `otherInformation`. Nothing would ever ask for what is configured there.
