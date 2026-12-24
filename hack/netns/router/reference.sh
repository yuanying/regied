#!/usr/bin/env bash
#
# The reference implementation of the device under test. Out of hand-written ip / nft
# it assembles, inside the router netns, a router that satisfies the checks the testbed
# makes.
#
# This is not part of the testbed; it is the replaceable side. Point
# REGIED_NETNS_ROUTER_SETUP at any script that honours the same contract (the handover
# described in ADR 0010) and the same tests can be run against an existing
# implementation or against one of our own.
#
# Usage: reference.sh up | down | resolicit
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib.sh
source "${here}/../lib.sh"

# The PPPoE link. Unless its name is pinned, it competes for numbers with the pppd on
# the provider side and ends up as ppp0 one time and ppp1 the next.
PPP_IF="ppp-wan"
PPP_LINKNAME="regied-netns"
PPP_OPTIONS="${RUNTIME_DIR}/router-pppd-options"
PPP_IP_UP="${RUNTIME_DIR}/router-ppp-ip-up"
PPP_PID_FILE="/var/run/ppp-${PPP_LINKNAME}.pid"

# The DS-Lite tunnel.
DSLITE_IF="dslite0"

DHCPCD_CONF="${RUNTIME_DIR}/router-dhcpcd.conf"
# The access concentrator the session last came up with.
CONCENTRATOR_RECORD="${RUNTIME_DIR}/router-concentrator"

# The routing tables. Policy routing picks between them per source range.
TABLE_PPPOE=1
TABLE_DSLITE=2
MARK_PPPOE=1
MARK_DSLITE=2

r() { nse "${NS_ROUTER}" "$@"; }

setup_sysctls() {
  ns_sysctl "${NS_ROUTER}" \
    net.ipv4.ip_forward=1 \
    net.ipv6.conf.all.forwarding=1 \
    net.ipv4.conf.all.rp_filter=0 \
    net.ipv4.conf.default.rp_filter=0 \
    net.ipv6.conf.all.accept_dad=0 \
    net.ipv6.conf.default.accept_dad=0
}

setup_lan() {
  r ip addr add "${ROUTER_LAN_IP}/${LAN_PREFIXLEN}" dev "${ROUTER_LAN_IF}"
  r ip link set "${ROUTER_LAN_IF}" up
}

# The WAN-side IPv6. On a real line the route comes from RA; in the testbed it is placed
# statically. DS-Lite rides on top of this IPv6 reachability. The prefix the LAN uses is
# delegated over DHCPv6 (start_dhcpcd).
setup_wan_v6() {
  r ip -6 addr add "${WAN_V6_ROUTER}/${WAN_V6_PREFIXLEN}" dev "${ROUTER_WAN_IF}"
  r ip link set "${ROUTER_WAN_IF}" up
  r ip -6 route replace default via "${WAN_V6_AFTR}" dev "${ROUTER_WAN_IF}"
}

# PPPoE. Credentials are read from files rather than written into the configuration.
#
# The session is dialled again when it drops, as when the provider moves the line to
# another access concentrator. The PPPoE link is created anew each time, and the route
# the policy routing table holds through it goes with it, so the ip-up script puts that
# route back, and has the delegation asked for again when the session came back from
# another concentrator (resolicit).
start_pppoe() {
  local user password
  user="$(cat "${PPPOE_USER_FILE}")"
  password="$(cat "${PPPOE_PASSWORD_FILE}")"

  cat >"${PPP_IP_UP}" <<SCRIPT
#!/bin/sh
# pppd hands its scripts a PATH without the sbin directories, where dhcpcd is.
PATH=/usr/local/sbin:/usr/sbin:/sbin:/usr/local/bin:/usr/bin:/bin
export PATH
ip route replace default dev "\$1" table ${TABLE_PPPOE}
"${here}/reference.sh" resolicit >>"${RUNTIME_DIR}/router-ip-up.log" 2>&1
SCRIPT
  chmod 0755 "${PPP_IP_UP}"

  umask 077
  cat >"${PPP_OPTIONS}" <<OPTS
plugin rp-pppoe.so
nic-${ROUTER_WAN_IF}
ifname ${PPP_IF}
linkname ${PPP_LINKNAME}
user "${user}"
password "${password}"
mtu ${PPPOE_MTU}
mru ${PPPOE_MTU}
noauth
noipdefault
nodefaultroute
noipv6
maxfail 3
persist
holdoff 1
ip-up-script ${PPP_IP_UP}
lcp-echo-interval 10
lcp-echo-failure 5
updetach
OPTS

  # Because of updetach, this call returns only once the IP layer is up.
  r pppd file "${PPP_OPTIONS}"
}

# The prefix-delegation client. dhcpcd keeps the lease, its renewals and its expiry, and
# calls reference-pd.sh with every change; the hook puts in place what the reference
# derives from the prefix. It solicits without waiting for an advertisement, as a
# client told to ask for a prefix does.
start_dhcpcd() {
  cat >"${DHCPCD_CONF}" <<CONF
ipv6only
noipv6rs
duid
option rapid_commit
interface ${ROUTER_WAN_IF}
  ia_pd 1/::/${PD_LENGTH}
CONF
  r dhcpcd -6 -b -f "${DHCPCD_CONF}" -c "${here}/reference-pd.sh" "${ROUTER_WAN_IF}"
}

# dhcpcd renames its processes ("dhcpcd: wan0 [ip6]"), so they are found by name. The
# reference router is the only dhcpcd the testbed runs.
dhcpcd_gone() {
  ! pgrep -x dhcpcd >/dev/null
}

# pppd's ip-up script calls this, with what the PPPoE plugin learned in the environment.
# When the session came up from an access concentrator other than the last one, the line
# may have moved to another of the provider's routers, which does not route the prefix
# dhcpcd holds. dhcpcd is stopped without releasing, its lease is forgotten, and it is
# started again, so that it solicits. The first session is only recorded.
resolicit() {
  local previous=""
  [[ -n "${MACREMOTE:-}" ]] || return 0
  [[ -f "${CONCENTRATOR_RECORD}" ]] && previous="$(cat "${CONCENTRATOR_RECORD}")"
  [[ "${MACREMOTE}" != "${previous}" ]] || return 0
  echo "${MACREMOTE}" >"${CONCENTRATOR_RECORD}"
  [[ -n "${previous}" ]] || return 0

  r dhcpcd -6 -x "${ROUTER_WAN_IF}" >/dev/null 2>&1 || true
  wait_for "dhcpcd to stop" 10 dhcpcd_gone || return 0
  rm -f /var/lib/dhcpcd/"${ROUTER_WAN_IF}"*.lease6 /var/lib/dhcpcd/"${ROUTER_WAN_IF}"-6.lease*
  start_dhcpcd
  log "the session came back from ${MACREMOTE}; the reference router solicits again"
}

# The B4 side of DS-Lite. Nothing is translated here; NAT44 is the AFTR's job.
#
# The local address is the one the delegation puts on the LAN, so the tunnel is created
# without one and the dhcpcd hook (reference-pd.sh) sets it once a prefix is delegated.
setup_dslite() {
  r ip link add "${DSLITE_IF}" type ip6tnl \
    mode ipip6 remote "${WAN_V6_AFTR}" dev "${ROUTER_WAN_IF}" \
    encaplimit none
  r ip addr add "${DSLITE_B4_IP}/${DSLITE_PREFIXLEN}" dev "${DSLITE_IF}"
  r ip link set "${DSLITE_IF}" mtu "${DSLITE_MTU}" up
}

# Routing. The default is DS-Lite; only the hosts named by the range use PPPoE.
#
# Each table also carries the LAN route. Without it, traffic whose destination is
# rewritten back to the LAN after it was marked (the hairpin case) would follow the
# default route and leave for the outside.
setup_routing() {
  r ip route replace "${LAN_CIDR}" dev "${ROUTER_LAN_IF}" table "${TABLE_PPPOE}"
  r ip route replace default dev "${PPP_IF}" table "${TABLE_PPPOE}"

  r ip route replace "${LAN_CIDR}" dev "${ROUTER_LAN_IF}" table "${TABLE_DSLITE}"
  r ip route replace default dev "${DSLITE_IF}" table "${TABLE_DSLITE}"

  r ip route replace default dev "${DSLITE_IF}"

  r ip rule add fwmark "${MARK_PPPOE}" lookup "${TABLE_PPPOE}" pref 10
  r ip rule add fwmark "${MARK_DSLITE}" lookup "${TABLE_DSLITE}" pref 20
}

# Policy routing / NAT / firewall / MSS clamping.
#
# The address handed out over PPPoE can differ on every connection, so it is read here
# and baked into the rules. Application replaces whole tables, so running this twice
# leaves the same state.
#
# A connection that arrived over PPPoE has the PPPoE mark saved on the connection, and a
# reply from the LAN restores it before the source ranges are looked at. That is what
# puts the reply to a forwarded connection back on PPPoE when the target's own traffic
# leaves by DS-Lite. The marking here runs before translation, so the save is not
# limited to forwarded connections; the restore is limited to what comes in from the LAN.
setup_nftables() {
  local global_ip
  global_ip="$(r ip -4 -oneline addr show dev "${PPP_IF}" | awk '{print $4}' | cut -d/ -f1)"
  [[ -n "${global_ip}" ]] || die "could not read the PPPoE address"
  log "the PPPoE global address is ${global_ip}"

  r nft -f - <<NFT
table ip pbr
delete table ip pbr
table ip pbr {
	chain prerouting {
		type filter hook prerouting priority mangle; policy accept;
		iifname "${ROUTER_LAN_IF}" ct direction reply ct mark != 0 meta mark set ct mark return
		iifname "${PPP_IF}" ct state new ct mark set ${MARK_PPPOE}
		iifname "${ROUTER_LAN_IF}" ip saddr ${PBR_PPPOE_RANGE_START}-${PBR_PPPOE_RANGE_END} meta mark set ${MARK_PPPOE} return
		iifname "${ROUTER_LAN_IF}" ip saddr ${LAN_CIDR} meta mark set ${MARK_DSLITE}
	}
}

table ip nat
delete table ip nat
table ip nat {
	chain prerouting {
		type nat hook prerouting priority dstnat; policy accept;
		iifname "${PPP_IF}" tcp dport ${FORWARD_WAN_PORT} dnat to ${CLIENT_SERVER_IP}:${FORWARD_LAN_PORT}
		iifname "${ROUTER_LAN_IF}" ip daddr ${global_ip} tcp dport ${FORWARD_WAN_PORT} dnat to ${CLIENT_SERVER_IP}:${FORWARD_LAN_PORT}
		iifname "${PPP_IF}" tcp dport ${FORWARD_DSLITE_HOST_WAN_PORT} dnat to ${CLIENT_DSLITE_IP}:${FORWARD_DSLITE_HOST_LAN_PORT}
		iifname "${ROUTER_LAN_IF}" ip daddr ${global_ip} tcp dport ${FORWARD_DSLITE_HOST_WAN_PORT} dnat to ${CLIENT_DSLITE_IP}:${FORWARD_DSLITE_HOST_LAN_PORT}
	}

	chain postrouting {
		type nat hook postrouting priority srcnat; policy accept;
		oifname "${ROUTER_LAN_IF}" ip saddr ${LAN_CIDR} ip daddr ${CLIENT_SERVER_IP} tcp dport ${FORWARD_LAN_PORT} snat to ${ROUTER_LAN_IP}
		oifname "${ROUTER_LAN_IF}" ip saddr ${LAN_CIDR} ip daddr ${CLIENT_DSLITE_IP} tcp dport ${FORWARD_DSLITE_HOST_LAN_PORT} snat to ${ROUTER_LAN_IP}
		oifname "${PPP_IF}" masquerade
	}
}

table inet filter
delete table inet filter
table inet filter {
	# The LAN hosts and subnets inside the delegation that the outside may reach. The
	# dhcpcd hook fills it from the prefix delegated now.
	set published {
		type ipv6_addr
		flags interval
	}

	chain input {
		type filter hook input priority filter; policy drop;
		ct state established,related accept
		ct state invalid drop
		iifname { "lo", "${ROUTER_LAN_IF}" } accept
		icmpv6 type { echo-request, echo-reply, destination-unreachable, packet-too-big, time-exceeded, parameter-problem, nd-router-solicit, nd-router-advert, nd-neighbor-solicit, nd-neighbor-advert } accept
		ip protocol icmp accept
		# ipip6 (protocol 4) arriving from the AFTR. DS-Lite return traffic comes in this way.
		iifname "${ROUTER_WAN_IF}" ip6 nexthdr 4 accept
		# The DHCPv6 server's replies, which carry the delegated prefix.
		iifname "${ROUTER_WAN_IF}" udp dport 546 accept
		iifname "${PPP_IF}" udp dport ${WG_PORT} accept
		iifname "wg-regied-test" meta l4proto ipv6-icmp accept
	}

	chain forward {
		type filter hook forward priority filter; policy drop;
		ct state established,related accept
		ct state invalid drop
		iifname "${ROUTER_LAN_IF}" accept
		iifname "wg-regied-test" oifname "${ROUTER_LAN_IF}" meta nfproto ipv6 accept
		ct status dnat accept
		iifname "${ROUTER_WAN_IF}" ip6 daddr @published tcp dport ${INBOUND_V6_PORT} accept
	}

	chain output {
		type filter hook output priority filter; policy accept;
	}
}

table inet mangle
delete table inet mangle
table inet mangle {
	chain forward {
		type filter hook forward priority mangle; policy accept;
		oifname { "${PPP_IF}", "${DSLITE_IF}" } tcp flags syn tcp option maxseg size set ${MSS_CLAMP}
	}
}
NFT
}

up() {
  setup_sysctls
  setup_lan
  setup_wan_v6
  setup_dslite
  start_pppoe
  setup_routing
  r ip link add wg-regied-test type wireguard
  r wg set wg-regied-test private-key "${WG_KEY}" listen-port "${WG_PORT}" fwmark "${MARK_PPPOE}" \
    peer "${WG_REMOTE_PUBLIC}" allowed-ips "${WG_REMOTE}/128" \
    peer "${WG_LOCAL_PUBLIC}" allowed-ips "${WG_LOCAL}/128"
  r ip -6 addr add "${WG_SERVER}/64" dev wg-regied-test
  r ip link set wg-regied-test mtu "$((PPPOE_MTU - 80))" up
  setup_nftables
  start_dhcpcd
  log "assembled the device under test (the reference implementation)"
}

down() {
  r dhcpcd -6 -x "${ROUTER_WAN_IF}" 2>/dev/null || true
  if [[ -f "${PPP_PID_FILE}" ]]; then
    kill "$(cat "${PPP_PID_FILE}")" 2>/dev/null || true
    rm -f "${PPP_PID_FILE}"
  fi
  # The whole netns goes away, so there is nothing else to clean up.
}

case "${1:-}" in
up) up ;;
down) down ;;
resolicit) resolicit ;;
*) die "usage: $(basename "$0") up|down|resolicit" ;;
esac
