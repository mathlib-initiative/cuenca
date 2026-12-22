package prep

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"regexp"
)

// Hosted sources use GitHub's HTTPS transport. Keep the allowlist off
// the local recipe path, which also supports private and file origins.
type hostedFetch struct{}

var githubOrigin = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9_-]+/[A-Za-z0-9_.-]+$`)

// Pin curl to the address we checked. Reject redirects even on an initial
// discovery request and disable proxy settings inherited from the host.
func publicFetchOptions(ctx context.Context, origin string) ([]string, error) {
	if !githubOrigin.MatchString(origin) {
		return nil, fmt.Errorf("%w: hosted fetch requires a GitHub HTTPS repository", ErrUnpinned)
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", "github.com")
	if err != nil {
		return nil, err
	}
	for _, addr := range addresses {
		if publicAddress(addr) {
			return []string{"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.curloptResolve=github.com:443:" + addr.String(), "-c", "protocol.file.allow=never", "-c", "protocol.ssh.allow=never"}, nil
		}
	}
	return nil, fmt.Errorf("no public GitHub address")
}

func publicAddress(a netip.Addr) bool {
	if !a.Is4() || !a.IsGlobalUnicast() || a.IsPrivate() {
		return false
	}
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"} {
		if netip.MustParsePrefix(p).Contains(a) {
			return false
		}
	}
	return true
}
