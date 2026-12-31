package autoselector

import (
	"context"
	"crypto/tls"
	"time"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// An exhausted selector deliberately rejects a SOCKS member even in its last
// fallback tier. A failed CONNECT through that selector alone cannot tell us
// whether only the normal URL-test destination is unreachable. During an
// explicit full recheck, give each failed member independent TLS destinations.
// Never use the system dialer or let SOCKS acceptance count as success.
func (s *AutoSelector) verifyExhaustion(epoch uint64) bool {
	s.access.Lock()
	defer s.access.Unlock()
	if s.Tag() != "proxy" || !s.checkPending || s.confirmedReturnSweep || s.suspended ||
		s.externalNetworkOffline || epoch != s.probeEpoch || s.roundsCompleted == 0 || len(s.tags) == 0 || len(s.qualified) > 0 {
		return false
	}
	now := time.Now()
	for _, tag := range s.tags {
		h := s.members[tag]
		if h == nil {
			return false
		}
		stats := h.stats(now)
		if stats.All == 0 || stats.Alive() {
			return false
		}
	}
	return true
}

func memberTLS(ctx context.Context, detour adapter.Outbound, host string, timeout time.Duration) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	conn, err := detour.DialContext(ctx, N.NetworkTCP, M.Socksaddr{Fqdn: host, Port: 443})
	if err != nil {
		return rttFailed, err
	}
	defer conn.Close()
	client := tls.Client(conn, &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12})
	if err = client.HandshakeContext(ctx); err != nil {
		return rttFailed, err
	}
	return max(time.Millisecond, time.Since(start)), nil
}

// A large country can have many unresponsive peers. Publish the first good
// response immediately. commitRound skips samples already recorded at this time.
func (s *AutoSelector) publishVerifiedMember(result probeResult) {
	s.access.Lock()
	defer s.access.Unlock()
	h := s.members[result.tag]
	if result.epoch != s.probeEpoch || s.suspended || s.externalNetworkOffline || s.ctx.Err() != nil ||
		result.value == rttFailed || h == nil || !h.lastProbe.Before(result.at) {
		return
	}
	h.put(result.value, result.at)
	h.clearCooldown()
	h.lastDialErr = ""
	s.evaluateLocked(result.at)
}
