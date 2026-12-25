package xray

import (
	"ThroneCore/gen"
	"context"
	"errors"

	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/serial"
	"github.com/xtls/xray-core/core"
	vlessoutbound "github.com/xtls/xray-core/proxy/vless/outbound"
	"github.com/xtls/xray-core/transport"
	"github.com/xtls/xray-core/transport/internet"
	"google.golang.org/protobuf/proto"
)

// Leave the stream, TLS and MUX settings on Xray's original outbound handler.
func protectVlessWSMux(config *core.Config) error {
	vlessType := serial.GetMessageType(&vlessoutbound.Config{})
	for _, handler := range config.GetOutbound() {
		settings := handler.GetProxySettings()
		if settings.GetType() != vlessType || handler.GetSenderSettings() == nil {
			continue
		}
		raw, err := handler.SenderSettings.GetInstance()
		if err != nil {
			return err
		}
		sender, ok := raw.(*proxyman.SenderConfig)
		if !ok {
			return errors.New("VLESS outbound has invalid sender settings")
		}
		mux := sender.GetMultiplexSettings()
		// Xray treats zero as its default concurrency and negative as disabled.
		if !mux.GetEnabled() || mux.GetConcurrency() < 0 || sender.GetStreamSettings().GetProtocolName() != "websocket" {
			continue
		}
		handler.ProxySettings = serial.ToTypedMessage(&gen.XrayVlessWsMuxConfig{Outbound: settings.Value})
	}
	return nil
}

type vlessWSMux struct {
	*vlessoutbound.Handler
	wiring *internet.ThroneWiring
}

func (h *vlessWSMux) Process(ctx context.Context, link *transport.Link, dialer internet.Dialer) error {
	// Xray starts shared MUX workers on a fresh context. Keep the worker's
	// cancellation and session metadata, restoring only the owning DNS and egress.
	return h.Handler.Process(internet.ContextWithThroneWiring(ctx, h.wiring), link, dialer)
}

func init() {
	common.Must(common.RegisterConfig((*gen.XrayVlessWsMuxConfig)(nil), func(ctx context.Context, config interface{}) (interface{}, error) {
		// SetOutboundDNS and SetEgress run after core.New and can change later.
		// Retain the instance's live wiring, never a request context or a snapshot.
		wiring := internet.ThroneWiringFromContext(ctx)
		if wiring == nil {
			return nil, errors.New("VLESS WebSocket MUX requires Xray instance wiring")
		}
		var original vlessoutbound.Config
		if err := proto.Unmarshal(config.(*gen.XrayVlessWsMuxConfig).GetOutbound(), &original); err != nil {
			return nil, err
		}
		handler, err := vlessoutbound.New(ctx, &original)
		if err != nil {
			return nil, err
		}
		return &vlessWSMux{Handler: handler, wiring: wiring}, nil
	}))
}
