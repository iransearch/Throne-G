package xray

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xtls/xray-core/app/proxyman"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/common/session"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/proxy/vless"
	mux "github.com/xtls/xray-core/proxy/vless/multiplex"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/splithttp"
	"golang.org/x/net/websocket"
)

func windowsMux(t *testing.T, cfg *core.Config, index int) *vless.Multiplex {
	t.Helper()
	v, err := cfg.Outbound[index].ProxySettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	if o, ok := v.(interface{ GetMultiplex() *vless.Multiplex }); ok {
		return o.GetMultiplex()
	}
	return nil
}

func windowsSender(t *testing.T, cfg *core.Config, index int) *proxyman.SenderConfig {
	t.Helper()
	v, err := cfg.Outbound[index].SenderSettings.GetInstance()
	if err != nil {
		t.Fatal(err)
	}
	return v.(*proxyman.SenderConfig)
}

func splitSettings(t *testing.T, s *internet.StreamConfig) *splithttp.Config {
	t.Helper()
	conf, err := s.GetEffectiveTransportSettings()
	if err != nil {
		t.Fatal(err)
	}
	c, ok := conf.(*splithttp.Config)
	if !ok {
		t.Fatalf("expected XHTTP, got %T", conf)
	}
	return c
}

// Use the files written by the Windows XhttpHeaderChecks generator, without
// parsing or adapting their JSON in this test. Never use live profile data.
func TestWindowsGeneratedTransport(t *testing.T) {
	dir := os.Getenv("IRSPEEDY_TRANSPORT_FIXTURES")
	if dir == "" {
		t.Skip("set IRSPEEDY_TRANSPORT_FIXTURES to the synthetic Windows generator output")
	}
	for _, name := range []string{"single", "pool", "probe"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join(dir, name+".json"))
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := buildXrayConfig(string(data))
			if err != nil {
				t.Fatal(err)
			}
			first := windowsSender(t, cfg, 0)
			if windowsMux(t, cfg, 0) != nil {
				t.Fatal("unrequested ordinary MUX")
			}
			up := splitSettings(t, first.StreamSettings)
			if up.DownloadSettings == nil {
				t.Fatal("missing separate download")
			}
			down := splitSettings(t, up.DownloadSettings)
			if up.Path != "/upload" || up.Host != "up.cdn.example" || up.Xmux.GetMaxConcurrency().GetFrom() != 8 || up.Xmux.GetCMaxReuseTimes().GetFrom() != 35 || up.Xmux.GetHMaxRequestTimes().GetFrom() != 120 || up.Xmux.GetHMaxReusableSecs().GetFrom() != 300 || up.Xmux.GetHKeepAlivePeriod() != 17 {
				t.Fatalf("incorrect upload limits or stream: %+v", up.Xmux)
			}
			if down.Host != "down.cdn.example" || up.DownloadSettings.GetPort() != 8443 || down.Xmux.GetMaxConnections().GetFrom() != 2 || down.Xmux.GetCMaxReuseTimes().GetFrom() != 24 || down.Xmux.GetHMaxRequestTimes().GetFrom() != 90 || down.Xmux.GetHMaxReusableSecs().GetFrom() != 200 || down.Xmux.GetHKeepAlivePeriod() != 11 {
				t.Fatalf("incorrect download limits or stream: %+v", down.Xmux)
			}
			if name != "single" {
				second := splitSettings(t, windowsSender(t, cfg, 1).StreamSettings)
				defaults := splitSettings(t, second.DownloadSettings).Xmux
				if second.Xmux.GetMaxConcurrency().GetFrom() != 3 || defaults.GetMaxConcurrency().GetTo() != 0 || defaults.GetMaxConnections().GetFrom() != 3 {
					t.Fatalf("same-CDN isolation or download defaults: %+v", defaults)
				}
				if windowsMux(t, cfg, 2) != nil {
					t.Fatal("XHTTP enabled regular mux")
				}
				ws := windowsMux(t, cfg, 3)
				if ws == nil || ws.MaxInnerConns != 13 || ws.XudpMaxInnerConns != 4 || ws.MaxConnections != 2 || ws.MaxReuseTimes != 25 || ws.XudpMaxReuseTimes != 32 || ws.XudpProxyUDP443 != "allow" {
					t.Fatalf("WebSocket policy: %+v", ws)
				}
				explicit := windowsSender(t, cfg, 4)
				m := windowsMux(t, cfg, 4)
				if m == nil || m.MaxInnerConns != 8 || m.XudpMaxInnerConns != 16 || m.MaxConnections != 0 || m.MaxReuseTimes != 1024 || m.XudpMaxReuseTimes != 1024 || m.XudpProxyUDP443 != "reject" || splitSettings(t, explicit.StreamSettings).Xmux.GetMaxConcurrency().GetFrom() != 6 {
					t.Fatalf("explicit XHTTP policy: %+v", m)
				}
			}
			instance, err := CreateXrayInstanceWithDeferredObservatory(string(data))
			if err != nil {
				t.Fatal(err)
			}
			if err := instance.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func multiplexFixture(port int, options string) string {
	return fmt.Sprintf(`{"log":{"loglevel":"none"},"outbounds":[{"protocol":"vless","tag":"test","settings":{"address":"127.0.0.1","port":%d,"id":"11111111-2222-4333-8444-555555555555","encryption":"none"%s},"streamSettings":{"network":"ws","wsSettings":{"path":"/mux-test"}}}]}`, port, options)
}

// Observe the actual wire command after WebSocket upgrade. Successful parsing
// alone would not detect a silent downgrade to unpooled VLESS.
func TestWindowsMuxWire(t *testing.T) {
	for _, tc := range []struct {
		name, opts string
		want       protocol.RequestCommand
	}{
		{"off", "", protocol.RequestCommandTCP},
		{"on", `,"multiplex":{"maxInnerConns":8,"xudpMaxInnerConns":16}`, protocol.RequestCommandMux},
		{"udp-only", `,"multiplex":{"xudpMaxInnerConns":16}`, protocol.RequestCommandTCP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan byte, 1)
			ws := httptest.NewServer(websocket.Server{Handler: func(c *websocket.Conn) {
				var h [19]byte
				c.SetReadDeadline(time.Now().Add(4 * time.Second))
				if _, err := io.ReadFull(c, h[:]); err == nil {
					select {
					case got <- h[18]:
					default:
					}
				}
			}})
			defer ws.Close()
			cfg := multiplexFixture(ws.Listener.Addr().(*net.TCPAddr).Port, tc.opts)
			instance, err := CreateXrayInstance(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			if err = instance.Start(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c, err := core.Dial(ctx, instance, xnet.TCPDestination(xnet.DomainAddress("target.invalid"), 443))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := c.Write([]byte("fixture")); err != nil {
				t.Fatal(err)
			}
			select {
			case cmd := <-got:
				if cmd != byte(tc.want) {
					t.Fatalf("wire command=%d want %d", cmd, tc.want)
				}
			case <-ctx.Done():
				t.Fatal("no command")
			}
		})
	}
}

type windowsMuxErrors chan error

func (ch windowsMuxErrors) SubmitError(err error) {
	select {
	case ch <- err:
	default:
	}
}

// Keep the logical UDP flows open together. Count the actual WebSocket
// connections, distinguishing normal VLESS UDP from a MUX command on the wire.
func TestWindowsMuxUDPWire(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		port         xnet.Port
		limits       string
		command      protocol.RequestCommand
		wantSockets  int32
	}{
		{"allow", "allow", 443, `"xudpMaxInnerConns":2`, protocol.RequestCommandMux, 2},
		{"skip", "skip", 443, `"xudpMaxInnerConns":2`, protocol.RequestCommandUDP, 3},
		{"reject", "reject", 443, `"xudpMaxInnerConns":2`, 0, 0},
		{"other-port", "reject", 8443, `"xudpMaxInnerConns":2`, protocol.RequestCommandMux, 2},
		{"shared", "allow", 443, `"xudpMaxInnerConns":0`, protocol.RequestCommandMux, 1},
		{"cap", "allow", 443, `"xudpMaxInnerConns":1,"maxConnections":2`, protocol.RequestCommandMux, 2},
		{"retire", "allow", 443, `"xudpMaxInnerConns":8,"xudpMaxReuseTimes":2`, protocol.RequestCommandMux, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			failures := make(windowsMuxErrors, 1)
			ctx = session.TrackedConnectionError(ctx, failures)
			var sockets atomic.Int32
			got := make(chan byte, 3)
			ws := httptest.NewServer(websocket.Server{Handler: func(c *websocket.Conn) {
				sockets.Add(1)
				deadline, _ := ctx.Deadline()
				c.SetReadDeadline(deadline)
				var h [19]byte
				if _, err := io.ReadFull(c, h[:]); err != nil {
					return
				}
				if h[17] != 0 || protocol.RequestCommand(h[18]) != tc.command {
					failures.SubmitError(fmt.Errorf("wire command=%d want %d", h[18], tc.command))
					return
				}
				for {
					if tc.command == protocol.RequestCommandMux {
						var meta mux.FrameMetadata
						if err := meta.Unmarshal(c, false); err != nil {
							return
						}
						if !meta.Option.Has(mux.OptionData) {
							continue
						}
						if meta.SessionStatus == mux.SessionStatusNew &&
							(meta.Target.Network != xnet.Network_UDP || meta.Target.Port != tc.port) {
							failures.SubmitError(fmt.Errorf("unexpected mux destination %v", meta.Target))
							return
						}
					} else {
						port, err := serial.ReadUint16(c)
						if err != nil || xnet.Port(port) != tc.port {
							failures.SubmitError(fmt.Errorf("unexpected UDP port %d", port))
							return
						}
						// The fixture destination is always an IPv4 literal.
						if _, err := io.CopyN(io.Discard, c, 5); err != nil {
							return
						}
					}
					var packet [3]byte // uint16 datagram length followed by one test byte
					if _, err := io.ReadFull(c, packet[:]); err != nil {
						return
					}
					if packet[0] != 0 || packet[1] != 1 {
						failures.SubmitError(fmt.Errorf("unexpected datagram size %x", packet[:2]))
						return
					}
					select {
					case got <- packet[2]:
					case <-ctx.Done():
						return
					}
					if tc.command == protocol.RequestCommandUDP {
						io.Copy(io.Discard, c)
						return
					}
				}
			}})
			defer ws.Close()
			opts := fmt.Sprintf(`,"multiplex":{"maxInnerConns":8,%s,"xudpProxyUDP443":%q}`, tc.limits, tc.policy)
			instance, err := CreateXrayInstance(multiplexFixture(ws.Listener.Addr().(*net.TCPAddr).Port, opts))
			if err != nil {
				t.Fatal(err)
			}
			defer instance.Close()
			if err := instance.Start(); err != nil {
				t.Fatal(err)
			}
			send := func(c net.Conn, i byte) {
				t.Helper()
				if _, err := c.Write([]byte{i}); err != nil && tc.wantSockets != 0 {
					t.Fatal(err)
				}
				// New Xray drains rejected datagrams until EOF, then reports rejection.
				if tc.wantSockets == 0 {
					_ = c.Close()
				}
				select {
				case err := <-failures:
					if tc.wantSockets != 0 || !strings.Contains(err.Error(), "XUDP rejected UDP/443") {
						t.Fatal(err)
					}
				case b := <-got:
					if tc.wantSockets == 0 || b != i {
						t.Fatalf("unexpected datagram %d on flow %d", b, i)
					}
				case <-ctx.Done():
					t.Fatalf("no UDP result on flow %d", i)
				}
			}
			var first net.Conn
			for i := byte(1); i <= 3; i++ {
				c, err := core.Dial(ctx, instance, xnet.UDPDestination(xnet.ParseAddress("192.0.2.1"), tc.port))
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close()
				if i == 1 {
					first = c
				}
				send(c, i)
			}
			if tc.name == "retire" {
				// Flow 3 needs a new worker. The old one must still carry flow 1.
				send(first, 4)
			}
			if n := sockets.Load(); n != tc.wantSockets {
				t.Fatalf("WebSocket connections=%d want %d", n, tc.wantSockets)
			}
		})
	}
}

func TestWindowsMultiplexValidation(t *testing.T) {
	for _, settings := range []string{`{"maxInnerConns":-1}`, `{"xudpMaxInnerConns":65536}`, `{"xudpProxyUDP443":"invalid"}`, `{"maxReuseTimes":-1}`, `{"maxConnections":-1}`, `{"maxInnerConns":"eight"}`} {
		if _, err := buildXrayConfig(multiplexFixture(443, `,"multiplex":`+settings)); err == nil {
			t.Fatal("invalid options accepted", settings)
		}
	}
	for _, policy := range []string{"allow", "skip", "reject"} {
		cfg, err := buildXrayConfig(multiplexFixture(443, `,"multiplex":{"maxInnerConns":4,"xudpMaxInnerConns":8,"xudpProxyUDP443":"`+policy+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		m := windowsMux(t, cfg, 0)
		if m == nil || m.XudpProxyUDP443 != policy || m.MaxReuseTimes != 1024 || m.XudpMaxReuseTimes != 1024 {
			t.Fatalf("invalid policy %+v", m)
		}
	}
}
