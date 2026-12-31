package xray

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/protocol"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/transport/internet"
	"golang.org/x/net/websocket"
)

func vlessMuxFixture(port int, network string, enabled bool, concurrency int) string {
	return fmt.Sprintf(`{
		"log":{"loglevel":"none"},
		"outbounds":[{
			"tag":"smart-proxy-0","protocol":"vless",
			"settings":{"address":"edge.invalid","port":%d,"id":"11111111-2222-4333-8444-555555555555","encryption":"none"},
			"streamSettings":{"network":%q,"wsSettings":{"path":"/mux-test"}},
			"mux":{"enabled":%t,"concurrency":%d}
		}]
	}`, port, network, enabled, concurrency)
}

func TestVlessWSMuxScope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		want   bool
	}{
		{"enabled", vlessMuxFixture(443, "ws", true, 8), true},
		{"default concurrency", vlessMuxFixture(443, "ws", true, 0), true},
		{"disabled", vlessMuxFixture(443, "ws", false, 8), false},
		{"negative concurrency", vlessMuxFixture(443, "ws", true, -1), false},
		{"TCP", vlessMuxFixture(443, "raw", true, 8), true},
		{"other protocol", `{"outbounds":[{"protocol":"freedom","streamSettings":{"network":"ws"},"mux":{"enabled":true,"concurrency":8}}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config, err := buildXrayConfig(tc.config)
			if err != nil {
				t.Fatal(err)
			}
			m := windowsMux(t, config, 0)
			if (m != nil && m.MaxInnerConns > 0) != tc.want {
				t.Fatalf("native mux: %v", m)
			}
		})
	}
}

func TestVlessWSMuxUsesOwningInstanceDNS(t *testing.T) {
	// A real upgrade and VLESS MUX header distinguish a working worker from
	// a successful local dispatch or a silent fallback to ordinary VLESS.
	received := make(chan error, 2)
	server := httptest.NewServer(websocket.Server{Handler: func(ws *websocket.Conn) {
		if req := ws.Request(); req.Method != http.MethodGet || req.URL.Path != "/mux-test" {
			received <- fmt.Errorf("unexpected WebSocket request")
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		var header [19]byte // version, UUID, empty addons, command
		_, err := io.ReadFull(ws, header[:])
		if err == nil && (header[17] != 0 || header[18] != byte(protocol.RequestCommandMux)) {
			err = fmt.Errorf("expected a VLESS MUX command")
		}
		received <- err
	}})
	defer server.Close()
	config := vlessMuxFixture(server.Listener.Addr().(*net.TCPAddr).Port, "ws", true, 8)

	// Keep both instances alive. Installing the probe resolver must never
	// replace the Pool resolver, even when both use the same server name.
	pool, err := CreateXrayInstanceWithDeferredObservatory(config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	probe, err := CreateXrayInstance(config)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	instances := []*core.Instance{pool, probe}
	resolvers := []*readinessDNS{{}, {}}
	for i, instance := range instances {
		resolvers[i].ready.Store(true)
		instance.SetOutboundDNS(resolvers[i], internet.ParseDomainStrategy("ForceIP"))
		if err := instance.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, instance := range instances {
		other := resolvers[1-i]
		before := other.calls.Load()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := core.Dial(ctx, instance, xnet.TCPDestination(xnet.DomainAddress("target.invalid"), 443))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("test")); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-received:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatalf("instance %d did not deliver the MUX header: %v", i, ctx.Err())
		}
		if resolvers[i].calls.Load() == 0 || other.calls.Load() != before {
			t.Fatalf("instance %d did not use its own resolver exclusively", i)
		}
	}
}

func TestLegacyOutboundMigration(t *testing.T) {
	for _, protocol := range []string{"vless", "vmess"} {
		config := fmt.Sprintf(`{"outbounds":[{"protocol":%q,"settings":{"vnext":[{"address":"edge.invalid","port":443,"users":[{"id":"11111111-2222-4333-8444-555555555555","encryption":"none"}]}]},"mux":{"enabled":true,"concurrency":13,"xudpConcurrency":4,"xudpProxyUDP443":"allow"}}]}`, protocol)
		cfg, err := buildXrayConfig(config)
		if err != nil {
			t.Fatal(protocol, err)
		}
		m := windowsMux(t, cfg, 0)
		if m == nil || m.MaxInnerConns != 13 || m.XudpMaxInnerConns != 4 || m.XudpProxyUDP443 != "allow" {
			t.Fatalf("lost legacy %s MUX: %v", protocol, m)
		}
	}
	for _, raw := range []string{
		`{"outbounds":[{"protocol":"vless","settings":{"vnext":[{},{}]}}]}`,
		`{"outbounds":[{"protocol":"vmess","settings":{"multiplex":{"maxInnerConns":4}},"mux":{"enabled":true}}]}`,
	} {
		if _, _, err := prepareXrayCustomOutbounds(raw); err == nil {
			t.Fatal("ambiguous legacy settings accepted")
		}
	}
}
