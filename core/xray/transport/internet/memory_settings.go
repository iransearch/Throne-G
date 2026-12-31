package internet

import (
	"context"
	"io"
	"reflect"
	"sync"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/net/cnc"
	"github.com/xtls/xray-core/transport/internet/finalmask"
)

// MemoryStreamConfig is a parsed form of StreamConfig. It is used to reduce the number of Protobuf parses.
type MemoryStreamConfig struct {
	Destination      *net.Destination
	ProtocolName     string
	ProtocolSettings interface{}
	SecurityType     string
	SecuritySettings interface{}
	FinalMask        *finalmask.FinalMask
	QuicParams       *QuicParams
	SocketSettings   *SocketConfig
	DownloadSettings *MemoryStreamConfig

	// A single owner per outbound, including outbounds with the same destination.
	transportMu     sync.Mutex
	transport       io.Closer
	transportClosed bool
	downloadOnce    sync.Once
	downloadErr     error
}

// AcquireTransport returns the current network generation, or nil after teardown.
// The factory only constructs state, never dials or acquires ThroneWiring's lock.
func (m *MemoryStreamConfig) AcquireTransport(newTransport func() io.Closer) io.Closer {
	m.transportMu.Lock()
	defer m.transportMu.Unlock()
	if m.transportClosed {
		return nil
	}
	if m.transport == nil {
		m.transport = newTransport()
	}
	return m.transport
}

func (m *MemoryStreamConfig) detachTransport(permanent bool) io.Closer {
	m.transportMu.Lock()
	defer m.transportMu.Unlock()
	old := m.transport
	m.transport = nil
	if permanent {
		m.transportClosed = true
	}
	return old
}

func (m *MemoryStreamConfig) CloseTransport() {
	if m != nil {
		if old := m.detachTransport(true); old != nil {
			_ = old.Close()
		}
	}
}

// Socket returns a complete immutable snapshot across SetEgress updates.
func (m *MemoryStreamConfig) Socket() *SocketConfig {
	if m == nil {
		return nil
	}
	m.transportMu.Lock()
	defer m.transportMu.Unlock()
	return m.SocketSettings
}

// DownloadStream keeps the decoded download leg and its registration for the
// whole outbound lifetime. A network reset only drops transport clients.
func (m *MemoryStreamConfig) DownloadStream(ctx context.Context, config *StreamConfig) (*MemoryStreamConfig, error) {
	m.downloadOnce.Do(func() {
		if m.DownloadSettings != nil {
			return
		}
		d, err := ToMemoryStreamConfig(config)
		if err != nil {
			m.downloadErr = err
			return
		}
		if sc := m.Socket(); sc != nil && sc.Penetrate {
			d.SocketSettings = sc
		}
		if w := ThroneWiringFromContext(ctx); w != nil {
			w.RegisterOutbound(d)
		}
		m.DownloadSettings = d
	})
	return m.DownloadSettings, m.downloadErr
}

// ToMemoryStreamConfig converts a StreamConfig to MemoryStreamConfig. It returns a default non-nil MemoryStreamConfig for nil input.
func ToMemoryStreamConfig(s *StreamConfig) (*MemoryStreamConfig, error) {
	ets, err := s.GetEffectiveTransportSettings()
	if err != nil {
		return nil, err
	}

	mss := &MemoryStreamConfig{
		ProtocolName:     s.GetEffectiveProtocol(),
		ProtocolSettings: ets,
	}

	if s != nil {
		if s.Address != nil {
			mss.Destination = &net.Destination{
				Address: s.Address.AsAddress(),
				Port:    net.Port(s.Port),
				Network: net.Network_TCP,
			}
		}
		mss.SocketSettings = s.SocketSettings
	}

	if s != nil && s.HasSecuritySettings() {
		ess, err := s.GetEffectiveSecuritySettings()
		if err != nil {
			return nil, err
		}
		mss.SecurityType = s.SecurityType
		mss.SecuritySettings = ess
	}
	if s != nil && (len(s.Tcpmasks) != 0 || len(s.Udpmasks) != 0) {
		var tcpMasks []finalmask.TCPMask
		var udpMasks []finalmask.UDPMask

		for i := range s.Tcpmasks {
			instance := common.Must2(s.Tcpmasks[i].GetInstance())
			tcpMasks = append(tcpMasks, instance.(finalmask.TCPMask))
		}
		for i := range s.Udpmasks {
			instance := common.Must2(s.Udpmasks[i].GetInstance())
			udpMasks = append(udpMasks, instance.(finalmask.UDPMask))
		}

		dialTCP := func(ctx context.Context, dest net.Destination) (net.Conn, error) {
			return DialSystem(ctx, dest, mss.Socket())
		}
		listen := func(ctx context.Context, addr net.Addr) (net.Listener, error) {
			return ListenSystem(ctx, addr, mss.Socket())
		}
		dialUDP := func(ctx context.Context, dest net.Destination) (net.PacketConn, net.Addr, error) {
			conn, err := DialSystem(ctx, dest, mss.Socket())
			if err != nil {
				return nil, nil, err
			}
			var newConn net.PacketConn
			var udpAddr net.Addr
			switch c := conn.(type) {
			case *net.PacketConnWrapper:
				newConn = c.PacketConn
				udpAddr = conn.RemoteAddr()
			case *cnc.Connection:
				newConn = &FakePacketConn{Conn: c}
				udpAddr = &net.UDPAddr{IP: []byte{0, 0, 0, 0}, Port: 0}
			default:
				panic(reflect.TypeOf(c))
			}
			return newConn, udpAddr, nil
		}
		listenPacket := func(ctx context.Context, addr net.Addr) (net.PacketConn, error) {
			return ListenSystemPacket(ctx, addr, mss.Socket())
		}
		mss.FinalMask = finalmask.NewFinalMask(tcpMasks, udpMasks, dialTCP, listen, dialUDP, listenPacket)
	}

	if s != nil && s.QuicParams != nil {
		mss.QuicParams = s.QuicParams
	}

	return mss, nil
}
