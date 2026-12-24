package link

import (
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

// A coordinator's addresses change: its router gives it another, or it gets
// Tailscale after its workers joined. So it tells each worker that links up
// where it is reached now, in AddressesHeader. A worker takes only the
// addresses: the key it pinned stays, so none of them can be someone else's.

// AddressesHeader lists the coordinator's URLs, comma-separated, best first.
// Coordinators from before it send none, and workers from before ignore it.
const AddressesHeader = "X-Takt-Addresses"

// maxAddresses is how many a worker learns: it dials them one by one.
const maxAddresses = 16

// FreshAddresses are the addresses a worker keeps of those it was told before
// (known) and now, linked at inUse; those it joined with stay beside them
// (WorkerConfig.Learned). What it is told replaces what it knew, by kind: a
// coordinator whose Tailscale isn't up yet names no tailnet address, and the
// one known from before is the only way back from elsewhere. inUse stays.
func FreshAddresses(inUse string, known, told []string) []string {
	var out []string
	kinds := map[string]bool{}
	add := func(u string) {
		if !slices.Contains(out, u) && len(out) < maxAddresses {
			out = append(out, u)
		}
	}
	for _, u := range told {
		if kind := addressKind(u); kind != "" {
			kinds[kind] = true
			add(u)
		}
	}
	if len(out) == 0 {
		return known
	}
	if !slices.Contains(out, inUse) {
		out = append(out[:min(len(out), maxAddresses-1)], inUse)
	}
	for _, u := range known {
		if kind := addressKind(u); kind != "" && !kinds[kind] {
			add(u)
		}
	}
	return out
}

// addressKind is the way a coordinator URL leads: "lan", "tailnet" or
// "public". It is "" for what no other machine reaches a coordinator at.
func addressKind(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	ip, err := netip.ParseAddr(host)
	switch {
	case err != nil && host == "localhost":
		return ""
	case err != nil && strings.HasSuffix(host, ".ts.net"):
		return "tailnet"
	case err != nil && (strings.HasSuffix(host, ".local") || !strings.Contains(host, ".")):
		return "lan"
	case err != nil:
		return "public"
	}
	switch ip = ip.Unmap(); {
	case ip.IsLoopback(), ip.IsUnspecified(), ip.IsMulticast():
		return ""
	case Tailnet4.Contains(ip), tailnet6.Contains(ip):
		return "tailnet"
	case ip.IsPrivate(), ip.IsLinkLocalUnicast():
		return "lan"
	}
	return "public"
}

// Tailnet4 and tailnet6 are where Tailscale's addresses are.
var (
	Tailnet4 = netip.MustParsePrefix("100.64.0.0/10")
	tailnet6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)
