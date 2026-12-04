package server

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// metadataBudget bounds the whole search. The link-local metadata address
// either answers immediately, on a cloud instance, or fails immediately, on
// everything else — the budget only matters on a network that blackholes it
// instead of refusing, and there it is the difference between a pause and a
// hang at startup.
const metadataBudget = 700 * time.Millisecond

// Reach describes how far the address a server is advertising actually goes.
type Reach int

const (
	// ReachAdvertised means the operator said what the address is, and we
	// take their word for it.
	ReachAdvertised Reach = iota
	// ReachPublic means a globally routable address: anyone can reach it.
	ReachPublic
	// ReachLocal means a private address: this network only.
	ReachLocal
)

// publicHost works out the host to put in invites, and how far it reaches.
//
// Most providers — DigitalOcean, Hetzner, Linode, Vultr — put the public
// address directly on the interface, so the routed address is already the
// answer. AWS, GCP and Azure hand the instance a private address and map a
// public one in front of it, and the only place that mapping is written down
// is the provider's metadata service.
func publicHost() (string, Reach) {
	local := LocalIP()
	if ip := net.ParseIP(local); ip != nil && isGloballyRoutable(ip) {
		return local, ReachPublic
	}
	if ip := fromMetadata(); ip != "" {
		return ip, ReachPublic
	}
	return local, ReachLocal
}

// isGloballyRoutable reports whether the outside world could route to this
// address. Carrier-grade NAT space counts as private: it is what an ISP or a
// mesh hands out, and neither is reachable from the internet at large.
//
// It is also the check that keeps hooks off the server's own network, so it
// errs on the side of "not public": special-purpose ranges that are not
// reachable from the internet are refused, and an IPv6 address that only
// wraps an IPv4 one (NAT64, 6to4, IPv4-compatible) is judged by the IPv4
// address inside it — otherwise 64:ff9b::7f00:1 would be loopback in
// disguise on any network with a NAT64 gateway.
func isGloballyRoutable(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
		return false
	}
	for _, n := range notRoutable {
		if n.Contains(ip) {
			return false
		}
	}
	if inner := embeddedIPv4(ip); inner != nil {
		return isGloballyRoutable(inner)
	}
	return ip.IsGlobalUnicast()
}

// notRoutable lists the special-purpose blocks (RFC 6890 and friends) that
// the standard library's predicates let through as global unicast.
var notRoutable = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{
		"0.0.0.0/8",       // "this network"
		"100.64.0.0/10",   // carrier-grade NAT, RFC 6598
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"240.0.0.0/4",     // reserved, and the broadcast address
		"::/96",           // IPv4-compatible (deprecated)
		"100::/64",        // discard
		"64:ff9b:1::/48",  // local-use NAT64, RFC 8215
		"2001:db8::/32",   // documentation
		"fec0::/10",       // site-local (deprecated)
	} {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic(err)
		}
		out = append(out, n)
	}
	return out
}()

// embeddedIPv4 returns the IPv4 address carried inside a well-known NAT64
// (64:ff9b::/96) or 6to4 (2002::/16) address, or nil.
func embeddedIPv4(ip net.IP) net.IP {
	if ip.To4() != nil || len(ip) != net.IPv6len {
		return nil
	}
	switch {
	case ip[0] == 0x00 && ip[1] == 0x64 && ip[2] == 0xff && ip[3] == 0x9b:
		for _, b := range ip[4:12] {
			if b != 0 {
				return nil
			}
		}
		return net.IPv4(ip[12], ip[13], ip[14], ip[15]) // 64:ff9b::/96, RFC 6052
	case ip[0] == 0x20 && ip[1] == 0x02: // 2002::/16, RFC 3056
		return net.IPv4(ip[2], ip[3], ip[4], ip[5])
	}
	return nil
}

// probe is one provider's way of being asked for the instance's public
// address.
type probe struct {
	name    string
	method  string
	url     string
	headers map[string]string
	// token, when set, is fetched first and sent as tokenHeader — AWS's
	// IMDSv2 refuses to answer without it.
	token       string
	tokenHeader string
}

var probes = []probe{
	{
		name:        "aws",
		method:      http.MethodGet,
		url:         "http://169.254.169.254/latest/meta-data/public-ipv4",
		token:       "http://169.254.169.254/latest/api/token",
		tokenHeader: "X-aws-ec2-metadata-token",
	},
	{
		name:    "gcp",
		method:  http.MethodGet,
		url:     "http://169.254.169.254/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip",
		headers: map[string]string{"Metadata-Flavor": "Google"},
	},
	{
		name:    "azure",
		method:  http.MethodGet,
		url:     "http://169.254.169.254/metadata/instance/network/interface/0/ipv4/ipAddress/0/publicIpAddress?api-version=2021-02-01",
		headers: map[string]string{"Metadata": "true"},
	},
	{
		name:   "digitalocean",
		method: http.MethodGet,
		url:    "http://169.254.169.254/metadata/v1/interfaces/public/0/ipv4/address",
	},
}

// A machine's public address does not change underneath a running process,
// and the search costs a round trip that a blackholing network turns into the
// full budget — so it is made once and remembered.
var (
	metadataOnce sync.Once
	metadataIP   string
)

// fromMetadata asks every provider at once and takes the first usable answer.
func fromMetadata() string {
	metadataOnce.Do(func() { metadataIP = askMetadata() })
	return metadataIP
}

func askMetadata() string {
	ctx, cancel := context.WithTimeout(context.Background(), metadataBudget)
	defer cancel()

	found := make(chan string, len(probes))
	for _, p := range probes {
		go func(p probe) {
			found <- p.run(ctx)
		}(p)
	}
	for range probes {
		select {
		case ip := <-found:
			if ip != "" {
				return ip
			}
		case <-ctx.Done():
			return ""
		}
	}
	return ""
}

func (p probe) run(ctx context.Context) string {
	client := &http.Client{
		// No proxy and no redirects: a metadata address is next door by
		// definition, and an HTTP_PROXY in the environment would send this
		// somewhere it has no business going.
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	headers := map[string]string{}
	for k, v := range p.headers {
		headers[k] = v
	}
	if p.token != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, p.token, nil)
		if err != nil {
			return ""
		}
		req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "60")
		resp, err := client.Do(req)
		if err != nil {
			return ""
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return ""
		}
		headers[p.tokenHeader] = strings.TrimSpace(string(body))
	}

	req, err := http.NewRequestWithContext(ctx, p.method, p.url, nil)
	if err != nil {
		return ""
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return ""
	}

	got := strings.TrimSpace(string(body))
	ip := net.ParseIP(got)
	if ip == nil || !isGloballyRoutable(ip) {
		return ""
	}
	return got
}

// hostOf pulls the hostname out of a base URL or a bare host string.
func hostOf(base string) string {
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	if h := u.Hostname(); h != "" {
		return h
	}
	return ""
}
