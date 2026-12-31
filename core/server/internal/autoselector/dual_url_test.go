package autoselector

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sagernet/sing-box/adapter/outbound"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

const testPrimaryProbe = "http://www.gstatic.com/generate_204"

// Serve both hosts through one member, without DNS, a system dial or any
// Internet access. The fake clock makes even two blocked requests deterministic.
type probeMember struct {
	testOutbound
	t     *testing.T
	hosts []string
	reply func(host string) int
}

func (m *probeMember) DialContext(ctx context.Context, network string, dst M.Socksaddr) (net.Conn, error) {
	if network != N.NetworkTCP || dst.Port != 80 {
		m.t.Errorf("unexpected probe %s %v", network, dst)
	}
	m.hosts = append(m.hosts, dst.Fqdn)
	status := m.reply(dst.Fqdn)
	if status == -2 {
		return nil, &net.DNSError{Err: "temporary DNS error", IsTemporary: true}
	}
	if status == -1 {
		return nil, errors.New("connection reset")
	}
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		req, err := http.ReadRequest(bufio.NewReader(server))
		if err != nil {
			m.t.Error(err)
			return
		}
		defer req.Body.Close()
		if req.Method != http.MethodHead || req.Host != dst.Fqdn || req.RequestURI != "/generate_204" {
			m.t.Errorf("unexpected request %s %s %s", req.Method, req.Host, req.RequestURI)
		}
		if status == 0 {
			// Block until the caller closes this request's own socket.
			_, _ = server.Read(make([]byte, 1))
			return
		}
		fmt.Fprintf(server, "HTTP/1.1 %d %s\r\nLocation: /wrong\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", status, http.StatusText(status))
	}()
	return client, nil
}

func dualURLFixture(t *testing.T) (*AutoSelector, *probeMember) {
	s := availabilityFixture(t)
	s.Adapter = outbound.NewAdapter(TypeAutoSelectorRoundRobin, "proxy", []string{N.NetworkTCP}, nil)
	s.link = testPrimaryProbe
	s.probeTimeout = 5 * time.Second
	m := &probeMember{t: t}
	m.Adapter = outbound.NewAdapter("socks", "a", []string{N.NetworkTCP, N.NetworkUDP}, nil)
	s.outbounds["a"] = m
	s.selectedTCP.Store(m)
	s.selectedUDP.Store(m)
	return s, m
}

func TestDualURLMemberProbe(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second int
		healthy       bool
	}{
		{"primary success", 204, 500, true},
		{"primary reset", -1, 204, true},
		{"redirect", 302, 204, true},
		{"intercepted", 200, 204, true},
		{"primary timeout", 0, 204, true},
		{"both failed", 500, 403, false},
		{"intercepted fallback", 503, 200, false},
		{"both blocked", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, m := dualURLFixture(t)
				flow := &trackedConn{}
				defer s.interruptGroup.NewConn(flow, false).Close()
				m.reply = func(host string) int {
					if host == "www.gstatic.com" {
						return tc.first
					}
					return tc.second
				}
				s.roundRobinTCP, s.roundRobinUDP = "b", "c"
				start := time.Now()
				results := s.probeBatch([]string{"a"}, true)
				if flow.closed {
					t.Fatal("first failure interrupted traffic before the final member result")
				}
				elapsed := time.Since(start)
				want := []string{"www.gstatic.com"}
				if tc.first != 204 {
					want = append(want, "cp.cloudflare.com")
				}
				if !slices.Equal(m.hosts, want) || elapsed > s.probeTimeout || (tc.first != 0 && elapsed != 0) {
					t.Fatalf("unexpected probe destinations or delay %v %v", m.hosts, elapsed)
				}
				if len(results) != 1 || (results[0].value != rttFailed) != tc.healthy || (results[0].err == nil) != tc.healthy {
					t.Fatalf("wrong member result %+v", results)
				}
				if tc.first == 0 && tc.second == 204 && (elapsed != 3*time.Second || results[0].value > time.Millisecond) {
					t.Fatal("slow primary used the fallback budget or inflated its measured latency")
				}
				s.commitRound(results, start)
				if tc.healthy && flow.closed {
					t.Fatal("successful probe interrupted an existing flow")
				}
				stats := s.members["a"].stats(time.Now())
				if stats.All != 1 || stats.Alive() != tc.healthy || s.members["a"].probes != 1 || s.roundsCompleted != 1 {
					t.Fatalf("expected one sample and one round, got %+v", stats)
				}
				if s.roundRobinTCP != "b" || s.roundRobinUDP != "c" {
					t.Fatal("probe moved a traffic cursor")
				}
			})
		})
	}
}

func TestScheduledDualURLProbe(t *testing.T) {
	for _, status := range []int{204, 500} {
		s, m := dualURLFixture(t)
		s.interval = 0 // Disable round jitter in the fixture.
		m.reply = func(host string) int {
			if host == "www.gstatic.com" {
				return -2
			}
			return status
		}
		results := s.probeBatch([]string{"a"}, false)
		if len(results) != 1 || len(m.hosts) != 2 || (results[0].value != rttFailed) != (status == 204) {
			t.Fatalf("incorrect scheduled result %+v for %v", results, m.hosts)
		}
		if status != 204 && !isLocalNetworkError(results[0].err) {
			t.Fatal("failure on both hosts erased evidence of a local outage")
		}
	}
}

func TestDualURLCancellation(t *testing.T) {
	for _, event := range []string{"cancel", "offline", "close"} {
		t.Run(event, func(t *testing.T) {
			s, m := dualURLFixture(t)
			parent, _, _ := s.networkProbeState()
			ctx, cancel := context.WithCancel(parent)
			defer cancel()
			m.reply = func(string) int {
				switch event {
				case "offline":
					s.NetworkUnavailable()
				case "close":
					_ = s.Close()
				default:
					cancel()
				}
				return -1
			}
			value, err := s.probeWithContext(ctx, m)
			if err == nil || value != rttFailed || len(m.hosts) != 1 {
				t.Fatalf("cancelled probe continued: %v %v", m.hosts, err)
			}
		})
	}
}

func TestDualURLDoesNotChangeOtherTargets(t *testing.T) {
	s, m := dualURLFixture(t)
	s.link = "http://custom.example/generate_204"
	m.reply = func(string) int { return -1 }
	if _, err := s.probe(m); err == nil || !slices.Equal(m.hosts, []string{"custom.example"}) {
		t.Fatalf("custom probe was redirected: %v %v", m.hosts, err)
	}
}
