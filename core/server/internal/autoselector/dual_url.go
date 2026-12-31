package autoselector

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const (
	primary204URL  = "http://www.gstatic.com/generate_204"
	fallback204URL = "http://cp.cloudflare.com/generate_204"
)

// Keep both attempts in one worker slot and return one health sample. A slow
// primary gets 3s of the normal 5s budget. A fast error leaves more time for
// the second host. Neither request goes back through the selector.
func (s *AutoSelector) probeMember204(ctx context.Context, member adapter.Outbound) (time.Duration, error) {
	first, cancel := context.WithTimeout(ctx, s.probeTimeout*3/5)
	delay, primaryErr := request204(first, member, primary204URL)
	cancel()
	if primaryErr == nil {
		return delay, nil
	}
	if ctx.Err() != nil {
		return rttFailed, ctx.Err()
	}
	if s.networkInterfaceDown() || (s.pause != nil && s.pause.IsPaused()) {
		return rttFailed, primaryErr
	}
	delay, err := request204(ctx, member, fallback204URL)
	if err != nil && isLocalNetworkError(primaryErr) {
		// Preserve local outage evidence if neither destination worked.
		return rttFailed, primaryErr
	}
	return delay, err
}

func request204(ctx context.Context, member adapter.Outbound, target string) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return rttFailed, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, target, nil)
	if err != nil {
		return rttFailed, err
	}
	start := time.Now()
	conn, err := member.DialContext(ctx, N.NetworkTCP, M.Socksaddr{Fqdn: req.URL.Hostname(), Port: 80})
	if err != nil {
		return rttFailed, err
	}
	defer conn.Close()
	if N.NeedHandshakeForWrite(conn) {
		start = time.Now()
	}
	// Each host needs its own probe socket. RoundTrip cannot follow a redirect
	// or use an environment proxy, and closing this socket leaves user flows alone.
	transport := &http.Transport{
		DialContext:            func(context.Context, string, string) (net.Conn, error) { return conn, nil },
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 16 << 10,
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return rttFailed, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return rttFailed, fmt.Errorf("expected HTTP 204 from %s, got %d", req.URL.Hostname(), resp.StatusCode)
	}
	return max(time.Millisecond, time.Since(start)), nil
}
