package splithttp

import (
	gotls "crypto/tls"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apernet/quic-go/http3"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/tls"
	"golang.org/x/net/http2"
)

func fixedXMUX(n int32) *RangeConfig { return &RangeConfig{From: n, To: n} }

// Trust only httptest's test certificate and verify its DNS name.
func loopTLS(server *httptest.Server, alpn string) *tls.Config {
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	return &tls.Config{ServerName: "example.com", NextProtocol: []string{alpn}, DisableSystemRoot: true,
		Certificate: []*tls.Certificate{{Certificate: ca, Usage: tls.Certificate_AUTHORITY_VERIFY}}}
}

func loopMember(t *testing.T, server *httptest.Server, downPort int, alpn string, up, down *XmuxConfig) *internet.MemoryStreamConfig {
	t.Helper()
	sec := serial.ToTypedMessage(loopTLS(server, alpn))
	outbound := &Config{Host: "cdn.example", Path: "/up", Mode: "packet-up", Headers: map[string]string{"X-Leg": "up"}, Xmux: up,
		DownloadSettings: &internet.StreamConfig{
			Address: xnet.NewIPOrDomain(xnet.LocalHostIP), Port: uint32(downPort), ProtocolName: protocolName,
			SecurityType: sec.Type, SecuritySettings: []*serial.TypedMessage{sec},
			TransportSettings: []*internet.TransportConfig{{ProtocolName: protocolName, Settings: serial.ToTypedMessage(
				&Config{Host: "cdn.example", Path: "/down", Headers: map[string]string{"X-Leg": "down"}, Xmux: down})}},
		}}
	m := &internet.MemoryStreamConfig{ProtocolName: protocolName, ProtocolSettings: outbound, SecuritySettings: loopTLS(server, "h2")}
	t.Cleanup(m.CloseTransport)
	return m
}

func loopHTTP2(t *testing.T, h http.Handler) (*httptest.Server, xnet.Destination) {
	t.Helper()
	s := httptest.NewUnstartedServer(h)
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	return s, xnet.TCPDestination(xnet.LocalHostIP, xnet.Port(s.Listener.Addr().(*net.TCPAddr).Port))
}

func wantMessage(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(8 * time.Second):
		t.Fatal("missing loopback request")
		return ""
	}
}

func TestIRSpeedyXMUXDownloadAndNetwork(t *testing.T) {
	downloads, uploads := make(chan string, 8), make(chan string, 8)
	s, dest := loopHTTP2(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.Host != "cdn.example" || r.TLS.ServerName != "example.com" {
			t.Errorf("unexpected request %s %s %s", r.Proto, r.Host, r.TLS.ServerName)
		}
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/down/") && r.Header.Get("X-Leg") == "down":
			downloads <- r.RemoteAddr
			_, _ = w.Write([]byte("d"))
		case r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/up/") && r.Header.Get("X-Leg") == "up":
			b, err := io.ReadAll(r.Body)
			if err != nil || string(b) != "u" {
				t.Errorf("upload %q %v", b, err)
			}
			uploads <- r.RemoteAddr
		default:
			t.Errorf("wrong path/headers %v %v", r.Method, r.URL.Path)
		}
	}))
	wiring := new(internet.ThroneWiring)
	ctx := internet.ContextWithThroneWiring(t.Context(), wiring)
	member := func() *internet.MemoryStreamConfig {
		m := loopMember(t, s, int(dest.Port), "h2", &XmuxConfig{CMaxReuseTimes: fixedXMUX(1)}, &XmuxConfig{MaxConcurrency: fixedXMUX(8)})
		wiring.RegisterOutbound(m)
		return m
	}
	a, b := member(), member()
	dial := func(m *internet.MemoryStreamConfig) (string, string) {
		t.Helper()
		c, err := Dial(ctx, dest, m)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err = c.Write([]byte("u")); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(c); err != nil || string(got) != "d" {
			t.Fatalf("download %q %v", got, err)
		}
		return wantMessage(t, uploads), wantMessage(t, downloads)
	}
	u1, d1 := dial(a)
	leg := a.DownloadSettings
	u2, d2 := dial(a)
	_, db := dial(b)
	if d1 != d2 || u1 == u2 || u1 == d1 || db == d1 || leg == b.DownloadSettings {
		t.Fatalf("carrier cross-talk: a=%v/%v %v/%v b=%v", u1, d1, u2, d2, db)
	}
	old := a.AcquireTransport(newDialState).(*dialState)
	resets := 0
	wiring.RegisterNetworkReset(func() {
		resets++
		// The callback must be able to acquire the wiring lock again.
		wiring.SetDNS(nil, internet.DomainStrategy_AS_IS)
	})
	wiring.SetEgress("", 0)
	if resets != 1 {
		t.Fatal("missing network reset")
	}
	if old.ctx.Err() == nil {
		t.Fatal("old carriers were not canceled")
	}
	old.clients.Range(func(key, _ any) bool { t.Fatal("carrier retained after route reset"); return false })
	_, d3 := dial(a)
	if d3 == d1 || a.DownloadSettings != leg {
		t.Fatal("reset reused a socket or rebuilt the download settings")
	}
	a.CloseTransport()
	a.CloseTransport()
	if _, err := Dial(ctx, dest, a); err == nil {
		t.Fatal("closed member reopened")
	}
	_, _ = dial(b)
}

func TestIRSpeedyXMUXConcurrentHTTP2(t *testing.T) {
	const count = 32
	arrived := make(chan string, count)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	server, dest := loopHTTP2(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 {
			t.Errorf("not HTTP/2")
		}
		arrived <- r.RemoteAddr
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("x"))
	}))
	m := loopMember(t, server, int(dest.Port), "h2", &XmuxConfig{MaxConnections: fixedXMUX(1)}, &XmuxConfig{MaxConcurrency: fixedXMUX(8)})
	defer release()
	var wg sync.WaitGroup
	ctx := t.Context()
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := Dial(ctx, dest, m)
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			if payload, err := io.ReadAll(c); err != nil || string(payload) != "x" {
				t.Errorf("read %q %v", payload, err)
			}
		}()
	}
	sockets := map[string]int{}
	for i := 0; i < count; i++ {
		sockets[wantMessage(t, arrived)]++
	}
	release()
	wg.Wait()
	if len(sockets) != 4 {
		t.Fatalf("expected 4 physical connections: %v", sockets)
	}
	for _, n := range sockets {
		if n != 8 {
			t.Fatalf("slot imbalance: %v", sockets)
		}
	}
}

func TestIRSpeedyXMUXHTTP3Reuse(t *testing.T) {
	// Use the same trusted certificate as the HTTP/2 fixture.
	s, dest := loopHTTP2(t, http.NotFoundHandler())
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addresses := make(chan string, 2)
	srv := http3.Server{TLSConfig: &gotls.Config{Certificates: s.TLS.Certificates}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 3 || r.Host != "cdn.example" {
			t.Errorf("not HTTP/3: %v %v", r.Proto, r.Host)
		}
		addresses <- r.RemoteAddr
		_, _ = w.Write([]byte("h3"))
	})}
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Serve(pc) }()
	t.Cleanup(func() { _ = srv.Close(); _ = pc.Close(); <-done })
	m := loopMember(t, s, pc.LocalAddr().(*net.UDPAddr).Port, "h3", nil, &XmuxConfig{MaxConnections: fixedXMUX(1)})
	for i := 0; i < 2; i++ {
		c, err := Dial(t.Context(), dest, m)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(c)
		_ = c.Close()
		if err != nil || string(body) != "h3" {
			t.Fatalf("HTTP/3 response %q %v", body, err)
		}
	}
	if wantMessage(t, addresses) != wantMessage(t, addresses) {
		t.Fatal("QUIC carrier was not reused")
	}
}

func TestIRSpeedyXMUXKeepAlive(t *testing.T) {
	d := newDialState().(*dialState)
	defer d.Close()
	dest := xnet.TCPDestination(xnet.LocalHostIP, 443)
	for _, tc := range []struct {
		period       int64
		want2, want3 time.Duration
	}{
		{-1, 0, 0}, {0, xnet.ChromeH2KeepAlivePeriod, xnet.QuicgoH3KeepAlivePeriod}, {9, 9 * time.Second, 9 * time.Second},
	} {
		m := &internet.MemoryStreamConfig{ProtocolSettings: &Config{Xmux: &XmuxConfig{HKeepAlivePeriod: tc.period}}, SecuritySettings: &tls.Config{NextProtocol: []string{"h2"}}}
		h2 := d.createHTTPClient(dest, m).(*DefaultDialerClient).client.Transport.(*http2.Transport)
		m.SecuritySettings = &tls.Config{NextProtocol: []string{"h3"}}
		h3 := d.createHTTPClient(dest, m).(*DefaultDialerClient).client.Transport.(*http3.Transport)
		if h2.ReadIdleTimeout != tc.want2 || h3.QUICConfig.KeepAlivePeriod != tc.want3 {
			t.Fatalf("incorrect keep-alive for %d", tc.period)
		}
	}
}

type lifetimeConn struct{ n atomic.Int32 }

func (c *lifetimeConn) IsClosed() bool { return c.n.Load() != 0 }
func (c *lifetimeConn) Close() error   { c.n.Add(1); return nil }

func TestIRSpeedyXMUXDrainsPendingPosts(t *testing.T) {
	m := NewXmuxManager(XmuxConfig{HMaxReusableSecs: fixedXMUX(1)}, func() XmuxConn { return new(lifetimeConn) })
	a := m.GetXmuxClient(t.Context())
	a.AddRunning()
	a.holdUpload()
	a.UnreusableAt = time.Now().Add(-time.Second)
	b := m.GetXmuxClient(t.Context())
	a.DoneRunning()
	if a == b || a.XmuxConn.IsClosed() {
		t.Fatal("active upload interrupted or expired carrier reused")
	}
	a.releaseUpload()
	a.maybeClose()
	if a.XmuxConn.(*lifetimeConn).n.Load() != 1 || b.XmuxConn.IsClosed() {
		t.Fatal("wrong close count")
	}
	m.Close()
}

func TestIRSpeedyXMUXRequestLimitAndInvalidLeg(t *testing.T) {
	d := newDialState().(*dialState)
	defer d.Close()
	dest := xnet.TCPDestination(xnet.LocalHostIP, 443)
	m := &internet.MemoryStreamConfig{ProtocolSettings: &Config{Xmux: &XmuxConfig{HMaxRequestTimes: fixedXMUX(2)}}}
	_, c, err := d.acquire(t.Context(), dest, m, true)
	if err != nil || !d.reserve(c) || d.reserve(c) {
		t.Fatal("request budget off by one", err)
	}
	_, next, err := d.acquire(t.Context(), dest, m, true)
	if err != nil || c == next || c.XmuxConn.IsClosed() {
		t.Fatal("active request not drained", err)
	}
	c.DoneRunning()
	next.DoneRunning()
	if !c.XmuxConn.IsClosed() {
		t.Fatal("expired carrier leaked")
	}
	bad := &internet.MemoryStreamConfig{ProtocolSettings: &Config{DownloadSettings: &internet.StreamConfig{}}}
	defer bad.CloseTransport()
	if _, err := Dial(t.Context(), dest, bad); err == nil {
		t.Fatal("accepted missing destination")
	}
	state := bad.AcquireTransport(newDialState).(*dialState)
	for _, manager := range state.managers {
		for _, client := range manager.xmuxClients {
			if client.Running.Load() != 0 {
				t.Fatal("failed dial leaked a slot")
			}
		}
	}
}

// A request limit retires a carrier for new streams without cutting the first
// response short. In contrast, disconnect must release the live socket now.
func TestIRSpeedyXMUXRetirementAndDisconnect(t *testing.T) {
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	closed := make(chan string, 2)
	opened := make(chan string, 2)
	var requests atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := requests.Add(1)
		opened <- r.RemoteAddr
		_, _ = w.Write([]byte("a"))
		w.(http.Flusher).Flush()
		if index == 1 {
			select {
			case <-finish:
				_, _ = w.Write([]byte("b"))
			case <-r.Context().Done():
			}
			return
		}
		<-r.Context().Done()
	}))
	s.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closed <- conn.RemoteAddr().String()
		}
	}
	s.EnableHTTP2 = true
	s.StartTLS()
	t.Cleanup(s.Close)
	t.Cleanup(release)
	port := s.Listener.Addr().(*net.TCPAddr).Port
	m := loopMember(t, s, port, "h2", nil, &XmuxConfig{HMaxRequestTimes: fixedXMUX(1)})
	dial := func() io.ReadCloser {
		t.Helper()
		c, err := Dial(t.Context(), xnet.TCPDestination(xnet.LocalHostIP, xnet.Port(port)), m)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		var b [1]byte
		if n, err := c.Read(b[:]); err != nil || n != 1 || b[0] != 'a' {
			t.Fatalf("opening stream: %q %v", b, err)
		}
		return c
	}
	first := dial()
	second := dial()
	old, next := wantMessage(t, opened), wantMessage(t, opened)
	if old == next {
		t.Fatal("request budget ignored")
	}
	release()
	if tail, err := io.ReadAll(first); err != nil || string(tail) != "b" {
		t.Fatalf("retirement interrupted active response: %q %v", tail, err)
	}
	_ = first.Close()
	if wantMessage(t, closed) != old {
		t.Fatal("retired connection still open")
	}
	m.CloseTransport()
	if wantMessage(t, closed) != next {
		t.Fatal("live socket survived disconnect")
	}
	if _, err := io.ReadAll(second); err == nil {
		t.Fatal("expected canceled second stream")
	}
}

func TestIRSpeedyXMUXConnectionLimit(t *testing.T) {
	sockets := make(chan string, 1)
	s, dest := loopHTTP2(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sockets <- r.RemoteAddr
		_, _ = w.Write([]byte("d"))
	}))
	m := loopMember(t, s, int(dest.Port), "h2", nil, &XmuxConfig{MaxConnections: fixedXMUX(2)})
	seen := map[string]bool{}
	for i := 0; i < 8; i++ {
		c, err := Dial(t.Context(), dest, m)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(c)
		_ = c.Close()
		if err != nil || string(data) != "d" {
			t.Fatalf("download %q %v", data, err)
		}
		seen[wantMessage(t, sockets)] = true
	}
	if len(seen) != 2 {
		t.Fatalf("got %d physical connections for maxConnections=2", len(seen))
	}
}

func TestIRSpeedyXMUXConcurrentNetworkReset(t *testing.T) {
	// Exercise live acquisitions, upload-leg registration, DNS wiring and
	// permanent teardown against simultaneous network notifications.
	w := new(internet.ThroneWiring)
	ctx := internet.ContextWithThroneWiring(t.Context(), w)
	m := &internet.MemoryStreamConfig{ProtocolSettings: &Config{}}
	w.RegisterOutbound(m)
	dest := xnet.TCPDestination(xnet.LocalHostIP, 443)
	download := &internet.StreamConfig{
		Address: xnet.NewIPOrDomain(dest.Address), Port: 443, ProtocolName: protocolName,
		TransportSettings: []*internet.TransportConfig{{ProtocolName: protocolName, Settings: serial.ToTypedMessage(&Config{})}},
	}
	ready := make(chan struct{})
	var wg sync.WaitGroup
	var carriers sync.Map
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-ready
			for j := 0; j < 20; j++ {
				down, err := m.DownloadStream(ctx, download)
				if err != nil {
					t.Error(err)
					return
				}
				_ = down.Socket()
				d, ok := m.AcquireTransport(newDialState).(*dialState)
				if !ok {
					return
				}
				_, c, err := d.acquire(ctx, dest, down, true)
				if err == nil {
					carriers.Store(c, struct{}{})
					c.DoneRunning()
				}
			}
		}()
	}
	close(ready)
	for i := 0; i < 25; i++ {
		w.SetEgress("", 0)
	}
	wg.Wait()
	m.CloseTransport()
	carriers.Range(func(k, _ any) bool {
		if !k.(*XmuxClient).XmuxConn.IsClosed() {
			t.Error("surviving carrier")
		}
		return true
	})
}
