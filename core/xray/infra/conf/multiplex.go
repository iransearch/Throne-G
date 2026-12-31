package conf

import (
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/common/errors"
)

// Map Throne's settings.multiplex onto the pinned core's per-outbound workers.
// Legacy settings.vnext, DNS wiring, transports and protocol handlers stay intact.
type MultiplexConfig struct {
	MaxInnerConns     int16  `json:"maxInnerConns"`
	XudpMaxInnerConns int16  `json:"xudpMaxInnerConns"`
	MaxConnections    int32  `json:"maxConnections"`
	MaxReuseTimes     int32  `json:"maxReuseTimes"`
	XudpMaxReuseTimes int32  `json:"xudpMaxReuseTimes"`
	XudpProxyUDP443   string `json:"xudpProxyUDP443"`
}

func (c MultiplexConfig) build() (*proxyman.MultiplexingConfig, error) {
	if c.MaxInnerConns < 0 || c.XudpMaxInnerConns < 0 || c.MaxConnections < 0 || c.MaxReuseTimes < 0 || c.XudpMaxReuseTimes < 0 {
		return nil, errors.New("multiplex counts must be non-negative")
	}
	switch c.XudpProxyUDP443 {
	case "":
		c.XudpProxyUDP443 = "reject"
	case "allow", "skip", "reject":
	default:
		return nil, errors.New("invalid multiplex UDP/443 policy")
	}
	if c.MaxInnerConns == 0 && c.XudpMaxInnerConns == 0 {
		return nil, nil
	}
	if c.MaxReuseTimes == 0 {
		c.MaxReuseTimes = 1024
	}
	if c.XudpMaxReuseTimes == 0 {
		c.XudpMaxReuseTimes = 1024
	}
	tcp := int32(c.MaxInnerConns)
	if tcp == 0 {
		tcp = -1
	} // Zero would implicitly enable TCP on the legacy handler.
	return &proxyman.MultiplexingConfig{Enabled: true, Concurrency: tcp, XudpConcurrency: int32(c.XudpMaxInnerConns), XudpProxyUDP443: c.XudpProxyUDP443, MaxConnections: c.MaxConnections, MaxReuseTimes: c.MaxReuseTimes, XudpMaxReuseTimes: c.XudpMaxReuseTimes}, nil
}
