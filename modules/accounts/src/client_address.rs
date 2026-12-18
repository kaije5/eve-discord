//! The address a request really came from, for rate limits only. Never an identity or a
//! credential.
//!
//! The peer address of the connection is the default. `X-Forwarded-For` is read only when the
//! peer is a configured trusted proxy, and then from the right: the nearest hop that is not a
//! trusted proxy is the client. Entries to its left were supplied by the client and are never
//! used, so a client cannot choose its own address.

use std::net::{IpAddr, Ipv6Addr};
use std::str::FromStr;

/// An address range: `10.0.0.0/8`, `fd00::/8`, or one host (`127.0.0.1`).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Cidr {
    network: IpAddr,
    prefix: u8,
}

/// Why a trusted-proxy entry was rejected.
#[derive(Debug, Clone, PartialEq, Eq, thiserror::Error)]
#[error("expected an IP address or CIDR range such as 10.0.0.0/8")]
pub struct CidrError;

impl FromStr for Cidr {
    type Err = CidrError;

    fn from_str(text: &str) -> Result<Self, CidrError> {
        let (address, prefix) = match text.split_once('/') {
            Some((address, prefix)) => (address, Some(prefix)),
            None => (text, None),
        };
        let network = IpAddr::from_str(address)
            .map_err(|_| CidrError)?
            .to_canonical();
        let max = if network.is_ipv4() { 32 } else { 128 };
        let prefix = match prefix {
            None => max,
            Some(prefix) => {
                if prefix.is_empty() || !prefix.bytes().all(|b| b.is_ascii_digit()) {
                    return Err(CidrError);
                }
                let prefix: u8 = prefix.parse().map_err(|_| CidrError)?;
                if prefix > max {
                    return Err(CidrError);
                }
                prefix
            }
        };
        Ok(Self { network, prefix })
    }
}

fn bits(ip: IpAddr) -> u128 {
    match ip {
        IpAddr::V4(v4) => u128::from(u32::from(v4)),
        IpAddr::V6(v6) => u128::from(v6),
    }
}

impl Cidr {
    /// Whether the range holds every address of its family (`/0`).
    #[must_use]
    pub fn is_catch_all(&self) -> bool {
        self.prefix == 0
    }

    #[must_use]
    pub fn contains(&self, ip: IpAddr) -> bool {
        let ip = ip.to_canonical();
        if ip.is_ipv4() != self.network.is_ipv4() {
            return false;
        }
        let width: u32 = if ip.is_ipv4() { 32 } else { 128 };
        let host_bits = width - u32::from(self.prefix);
        // A shift by the full width would overflow; a zero-length prefix matches everything.
        host_bits >= width || (bits(ip) >> host_bits) == (bits(self.network) >> host_bits)
    }
}

/// The proxies whose `X-Forwarded-For` header is believed. Empty by default: no header is trusted.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct TrustedProxies(Vec<Cidr>);

impl FromIterator<Cidr> for TrustedProxies {
    fn from_iter<T: IntoIterator<Item = Cidr>>(iter: T) -> Self {
        Self(iter.into_iter().collect())
    }
}

impl TrustedProxies {
    #[must_use]
    pub fn contains(&self, ip: IpAddr) -> bool {
        self.0.iter().any(|cidr| cidr.contains(ip))
    }

    #[must_use]
    pub fn is_empty(&self) -> bool {
        self.0.is_empty()
    }
}

/// The client address of a request: `peer` unless it is a trusted proxy, in which case the
/// nearest untrusted hop of `forwarded_for` (the joined `X-Forwarded-For` values). An empty,
/// unreadable or fully trusted chain gives the proxy's own address, so such requests share the
/// proxy's budget rather than gaining an address of their choosing.
#[must_use]
pub fn client_address(
    peer: IpAddr,
    forwarded_for: Option<&str>,
    trusted: &TrustedProxies,
) -> IpAddr {
    let peer = peer.to_canonical();
    if !trusted.contains(peer) {
        return peer;
    }
    let Some(chain) = forwarded_for else {
        return peer;
    };
    for hop in chain.rsplit(',') {
        let Ok(hop) = IpAddr::from_str(hop.trim()) else {
            return peer;
        };
        if !trusted.contains(hop) {
            return hop.to_canonical();
        }
    }
    peer
}

/// The key a rate limit counts under: an IPv4 address as is, an IPv6 address by its /64 network,
/// because one subscriber usually holds a whole /64 and could otherwise pick a fresh address for
/// every request.
#[must_use]
pub fn rate_limit_key(ip: IpAddr) -> String {
    match ip.to_canonical() {
        IpAddr::V4(v4) => v4.to_string(),
        IpAddr::V6(v6) => {
            let network = u128::from(v6) & !((1u128 << 64) - 1);
            format!("{}/64", Ipv6Addr::from(network))
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ip(text: &str) -> IpAddr {
        text.parse().unwrap()
    }

    fn proxies(items: &[&str]) -> TrustedProxies {
        items.iter().map(|i| i.parse::<Cidr>().unwrap()).collect()
    }

    #[test]
    fn cidr_parses_hosts_and_ranges_and_rejects_nonsense() {
        assert!("10.0.0.0/8"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("10.9.8.7")));
        assert!(!"10.0.0.0/8"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("11.0.0.1")));
        assert!("127.0.0.1"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("127.0.0.1")));
        assert!(!"127.0.0.1"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("127.0.0.2")));
        assert!("fd00::/8".parse::<Cidr>().unwrap().contains(ip("fd12::1")));
        assert!(!"fd00::/8".parse::<Cidr>().unwrap().contains(ip("fe80::1")));
        assert!("0.0.0.0/0"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("203.0.113.9")));
        // A family never matches the other one, except an IPv4 address written as IPv6.
        assert!(!"10.0.0.0/8"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("fd00::1")));
        assert!("10.0.0.0/8"
            .parse::<Cidr>()
            .unwrap()
            .contains(ip("::ffff:10.1.2.3")));
        for bad in [
            "",
            "nope",
            "10.0.0.0/33",
            "::1/129",
            "10.0.0.0/-1",
            "10.0.0.0/",
            "/8",
            "1.2.3.4/8/9",
        ] {
            assert!(bad.parse::<Cidr>().is_err(), "{bad:?} must be rejected");
        }
    }

    #[test]
    fn without_trusted_proxies_the_header_is_ignored() {
        let none = TrustedProxies::default();
        assert_eq!(
            client_address(ip("203.0.113.9"), Some("198.51.100.1"), &none),
            ip("203.0.113.9")
        );
    }

    #[test]
    fn a_header_from_an_untrusted_peer_is_ignored() {
        let trusted = proxies(&["10.0.0.0/8"]);
        assert_eq!(
            client_address(ip("203.0.113.9"), Some("198.51.100.1"), &trusted),
            ip("203.0.113.9")
        );
    }

    #[test]
    fn a_trusted_peer_gives_the_client_it_reports() {
        let trusted = proxies(&["10.0.0.1"]);
        assert_eq!(
            client_address(ip("10.0.0.1"), Some("198.51.100.1"), &trusted),
            ip("198.51.100.1")
        );
    }

    #[test]
    fn the_nearest_untrusted_hop_wins_so_a_client_cannot_forge_its_address() {
        let trusted = proxies(&["10.0.0.0/8"]);
        // The client sent "1.1.1.1"; the first proxy appended the real address it saw.
        assert_eq!(
            client_address(ip("10.0.0.1"), Some("1.1.1.1, 198.51.100.7"), &trusted),
            ip("198.51.100.7")
        );
        // Trusted hops in between are skipped.
        assert_eq!(
            client_address(
                ip("10.0.0.1"),
                Some("1.1.1.1, 198.51.100.7, 10.0.0.2"),
                &trusted
            ),
            ip("198.51.100.7")
        );
    }

    #[test]
    fn a_missing_empty_or_all_trusted_header_falls_back_to_the_peer() {
        let trusted = proxies(&["10.0.0.0/8"]);
        for header in [None, Some(""), Some("  "), Some("10.0.0.5, 10.0.0.6")] {
            assert_eq!(
                client_address(ip("10.0.0.1"), header, &trusted),
                ip("10.0.0.1"),
                "{header:?}"
            );
        }
    }

    #[test]
    fn an_unreadable_hop_stops_the_walk_at_the_proxy() {
        let trusted = proxies(&["10.0.0.0/8"]);
        for header in ["garbage", "1.2.3.4, garbage", "1.2.3.4, 10.0.0.5, unknown"] {
            assert_eq!(
                client_address(ip("10.0.0.1"), Some(header), &trusted),
                ip("10.0.0.1"),
                "{header}"
            );
        }
    }

    #[test]
    fn ipv4_mapped_peers_match_ipv4_rules() {
        let trusted = proxies(&["10.0.0.0/8"]);
        assert_eq!(
            client_address(ip("::ffff:10.0.0.1"), Some("198.51.100.1"), &trusted),
            ip("198.51.100.1")
        );
    }

    #[test]
    fn rate_limit_key_groups_an_ipv6_network_and_keeps_ipv4_exact() {
        assert_eq!(rate_limit_key(ip("203.0.113.9")), "203.0.113.9");
        assert_eq!(rate_limit_key(ip("::ffff:203.0.113.9")), "203.0.113.9");
        assert_eq!(
            rate_limit_key(ip("2001:db8:1:2:aaaa:bbbb:cccc:dddd")),
            rate_limit_key(ip("2001:db8:1:2:1::9"))
        );
        assert_ne!(
            rate_limit_key(ip("2001:db8:1:2::1")),
            rate_limit_key(ip("2001:db8:1:3::1"))
        );
    }
}
