package splithttp

import (
	"context"
	gotls "crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/http3"
	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/errors"
	"github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/common/net/cnc"
	"github.com/xtls/xray-core/common/signal/done"
	"github.com/xtls/xray-core/transport/internet"
	"github.com/xtls/xray-core/transport/internet/browser_dialer"
	"github.com/xtls/xray-core/transport/internet/hysteria/congestion"
	"github.com/xtls/xray-core/transport/internet/hysteria/congestion/bbr"
	"github.com/xtls/xray-core/transport/internet/reality"
	"github.com/xtls/xray-core/transport/internet/stat"
	"github.com/xtls/xray-core/transport/internet/tls"
	"github.com/xtls/xray-core/transport/pipe"
	"golang.org/x/net/http2"
)

type dialerConf struct {
	net.Destination
	*internet.MemoryStreamConfig
}

// Each outbound owns its dial state. Download/upload settings are separate keys
// even if both address the same CDN. No process-global map or cleanup ticker.
type dialState struct {
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	managers map[dialerConf]*XmuxManager
	// Also track retired carriers until the last in-flight POST drains.
	clients sync.Map
}

func newDialState() io.Closer {
	ctx, cancel := context.WithCancel(context.Background())
	return &dialState{ctx: ctx, cancel: cancel, managers: make(map[dialerConf]*XmuxManager)}
}

func (d *dialState) Close() error {
	d.mu.Lock()
	d.cancel()
	d.managers = nil
	d.mu.Unlock()
	d.clients.Range(func(key, _ any) bool { _ = key.(*DefaultDialerClient).Close(); return true })
	return nil
}

// Selection and slot reservation are one operation. Holding only a reference
// until Dial returns can let all simultaneous dials choose the same carrier.
func (d *dialState) acquire(ctx context.Context, dest net.Destination, settings *internet.MemoryStreamConfig, request bool) (DialerClient, *XmuxClient, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	cfg := settings.ProtocolSettings.(*Config)
	if browser_dialer.HasBrowserDialer() && reality.ConfigFromStreamSettings(settings) == nil {
		return &BrowserDialerClient{transportConfig: cfg}, nil, nil
	}
	key := dialerConf{dest, settings}
	m := d.managers[key]
	if m == nil {
		var config XmuxConfig
		if cfg.Xmux != nil {
			config = *cfg.Xmux
		}
		m = NewXmuxManager(config, func() XmuxConn { return d.createHTTPClient(dest, settings) })
		d.managers[key] = m
	}
	c := m.GetXmuxClient(ctx)
	c.AddRunning()
	if request {
		c.LeftRequests.Add(-1)
	}
	return c.XmuxConn.(DialerClient), c, nil
}

// A POST or the second half of a shared stream-up consumes a request too.
// The last permitted request belongs to this carrier, not its replacement.
func (d *dialState) reserve(c *XmuxClient) bool {
	if c == nil {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ctx.Err() != nil || c.XmuxConn.IsClosed() || c.LeftRequests.Load() <= 0 ||
		(!c.UnreusableAt.IsZero() && !time.Now().Before(c.UnreusableAt)) {
		return false
	}
	c.LeftRequests.Add(-1)
	return true
}

func decideHTTPVersion(tlsConfig *tls.Config, realityConfig *reality.Config) string {
	if realityConfig != nil {
		return "2"
	}
	if tlsConfig == nil {
		return "1.1"
	}
	if len(tlsConfig.NextProtocol) != 1 {
		return "2"
	}
	if tlsConfig.NextProtocol[0] == "http/1.1" {
		return "1.1"
	}
	if tlsConfig.NextProtocol[0] == "h3" {
		return "3"
	}
	return "2"
}

func (d *dialState) createHTTPClient(dest net.Destination, streamSettings *internet.MemoryStreamConfig) DialerClient {
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP // better to keep this line
	}

	var gotlsConfig *gotls.Config

	if tlsConfig != nil {
		gotlsConfig = tlsConfig.GetTLSConfig(tls.WithDestination(dest))
	}

	transportConfig := streamSettings.ProtocolSettings.(*Config)

	ctx, cancel := context.WithCancel(d.ctx)
	client := &DefaultDialerClient{owner: d, ctx: ctx, cancel: cancel, transportConfig: transportConfig}
	dialContext := func(ctxInner context.Context) (net.Conn, error) {
		dialCtx, stop := context.WithCancel(ctxInner)
		unlink := context.AfterFunc(ctx, stop)
		defer unlink()
		defer stop()
		var conn net.Conn
		var err error
		if streamSettings.FinalMask != nil {
			conn, err = streamSettings.FinalMask.DialTCP(dialCtx, dest)
		} else {
			conn, err = internet.DialSystem(dialCtx, dest, streamSettings.Socket())
		}
		if err != nil {
			return nil, err
		}

		socket := &carrierSocket{Conn: conn, owner: client}
		client.sockets.Store(socket, struct{}{})
		if err := ctx.Err(); err != nil {
			_ = socket.Close()
			return nil, err
		}
		conn = socket
		if realityConfig != nil {
			wrapped, err := reality.UClient(conn, realityConfig, dialCtx, dest)
			if err != nil {
				_ = conn.Close()
			}
			return wrapped, err
		}

		if gotlsConfig != nil {
			if fingerprint := tls.GetFingerprint(tlsConfig.Fingerprint); fingerprint != nil {
				conn = tls.UClient(conn, gotlsConfig, fingerprint)
			} else {
				conn = tls.Client(conn, gotlsConfig)
			}
			handshakeCtx, cancel := context.WithTimeout(dialCtx, 10*time.Second)
			defer cancel()
			if err := conn.(tls.Interface).HandshakeContext(handshakeCtx); err != nil {
				_ = conn.Close()
				return nil, err
			}
		}

		return conn, nil
	}

	var keepAlivePeriod time.Duration
	if transportConfig.Xmux != nil {
		const maxPeriod = int64((1<<63 - 1) / time.Second)
		seconds := transportConfig.Xmux.HKeepAlivePeriod
		keepAlivePeriod = time.Duration(max(int64(-1), min(seconds, maxPeriod))) * time.Second
	}

	var transport http.RoundTripper

	if httpVersion == "3" {
		quicParams := streamSettings.QuicParams
		if quicParams == nil {
			quicParams = &internet.QuicParams{
				BbrProfile: string(bbr.ProfileStandard),
			}
		}

		quicConfig := &quic.Config{
			InitialStreamReceiveWindow:     quicParams.InitStreamReceiveWindow,
			MaxStreamReceiveWindow:         quicParams.MaxStreamReceiveWindow,
			InitialConnectionReceiveWindow: quicParams.InitConnReceiveWindow,
			MaxConnectionReceiveWindow:     quicParams.MaxConnReceiveWindow,
			MaxIdleTimeout:                 time.Duration(quicParams.MaxIdleTimeout) * time.Second,
			KeepAlivePeriod:                time.Duration(quicParams.KeepAlivePeriod) * time.Second,
			MaxIncomingStreams:             quicParams.MaxIncomingStreams,
			DisablePathMTUDiscovery:        quicParams.DisablePathMtuDiscovery || (runtime.GOOS != "linux" && runtime.GOOS != "windows" && runtime.GOOS != "darwin"),
			ChromeParrot:                   !quicParams.DisableChromeParrot,
		}
		if quicParams.MaxIdleTimeout == 0 {
			quicConfig.MaxIdleTimeout = net.ConnIdleTimeout
		}
		if quicParams.KeepAlivePeriod == 0 {
			if keepAlivePeriod == 0 {
				quicConfig.KeepAlivePeriod = net.QuicgoH3KeepAlivePeriod
			} else if keepAlivePeriod > 0 {
				quicConfig.KeepAlivePeriod = keepAlivePeriod
			}
		}
		if quicParams.MaxIncomingStreams == 0 {
			// these two are defaults of quic-go/http3. the default of quic-go (no
			// http3) is different, so it is hardcoded here for clarity.
			// https://github.com/quic-go/quic-go/blob/b8ea5c798155950fb5bbfdd06cad1939c9355878/http3/client.go#L36-L39
			quicConfig.MaxIncomingStreams = -1
		}

		transport = &http3.Transport{
			QUICConfig:      quicConfig,
			TLSClientConfig: gotlsConfig,
			Dial: func(ctx context.Context, addr string, tlsCfg *gotls.Config, cfg *quic.Config) (*quic.Conn, error) {
				var pktConn net.PacketConn
				var udpAddr net.Addr
				if streamSettings.FinalMask != nil {
					conn, err := streamSettings.FinalMask.DialUDP(ctx, dest)
					if err != nil {
						return nil, errors.New("failed to dial to dest").Base(err)
					}
					wrapper, ok := conn.(*net.PacketConnWrapper)
					if !ok {
						_ = conn.Close()
						return nil, errors.New("unexpected XHTTP UDP socket")
					}
					pktConn = wrapper.PacketConn
					udpAddr = conn.RemoteAddr()
				} else {
					conn, err := internet.DialSystem(ctx, dest, streamSettings.Socket())
					if err != nil {
						return nil, errors.New("failed to dial to dest").Base(err)
					}
					switch c := conn.(type) {
					case *net.PacketConnWrapper:
						pktConn = c.PacketConn
						udpAddr = c.RemoteAddr()
					case *cnc.Connection:
						pktConn = &internet.FakePacketConn{Conn: c}
						udpAddr = &net.UDPAddr{IP: []byte{0, 0, 0, 0}}
					default:
						_ = conn.Close()
						return nil, errors.New("unsupported XHTTP UDP socket")
					}
				}

				tr := &quic.Transport{Conn: pktConn, DisableGSO: quicParams.DisableGSO}

				if !quicParams.DisableChromeParrot {
					tr.ConnectionIDGenerator = quic.ZeroLengthConnectionIDGenerator{}
					tlsCfg.GetCertificate = nil
				}

				conn, err := tr.DialEarly(ctx, udpAddr, tlsCfg, cfg)
				// A proxied UDP read can be unbounded. Close the socket before
				// waiting for the QUIC transport loop on either path.
				closeUDP := func() { _ = pktConn.Close(); _ = tr.Close() }
				if err != nil {
					closeUDP()
					return nil, err
				}
				context.AfterFunc(conn.Context(), closeUDP)

				switch quicParams.Congestion {
				case "reno":
				case "", "bbr":
					congestion.UseBBR(conn, bbr.Profile(quicParams.BbrProfile))
				case "force-brutal":
					congestion.UseBrutal(conn, quicParams.BrutalUp, quicParams.BrutalDisableLossCompensation)
				default:
					_ = conn.CloseWithError(0, "")
					return nil, errors.New("invalid XHTTP congestion setting")
				}

				return conn, nil
			},
		}
	} else if httpVersion == "2" {
		if keepAlivePeriod == 0 {
			keepAlivePeriod = net.ChromeH2KeepAlivePeriod
		}
		if keepAlivePeriod < 0 {
			keepAlivePeriod = 0
		}
		transport = &http2.Transport{
			DialTLSContext: func(ctxInner context.Context, network string, addr string, cfg *gotls.Config) (net.Conn, error) {
				return dialContext(ctxInner)
			},
			IdleConnTimeout: net.ConnIdleTimeout,
			ReadIdleTimeout: keepAlivePeriod,
		}
	} else {
		httpDialContext := func(ctxInner context.Context, network string, addr string) (net.Conn, error) {
			return dialContext(ctxInner)
		}

		transport = &http.Transport{
			DialTLSContext:  httpDialContext,
			DialContext:     httpDialContext,
			IdleConnTimeout: net.ConnIdleTimeout,
			// chunked transfer download with KeepAlives is buggy with
			// http.Client and our custom dial context.
			DisableKeepAlives: true,
		}
	}

	client.client = &http.Client{Transport: transport}
	if httpVersion == "1.1" {
		// Download uses chunked transfer with keep-alive disabled. Give POSTs a
		// standard, explicitly closable pool instead of retaining sockets in sync.Pool.
		uploads := transport.(*http.Transport).Clone()
		uploads.DisableKeepAlives = false
		client.uploadClient = &http.Client{Transport: uploads}
	}
	d.clients.Store(client, struct{}{})
	return client
}

func init() {
	common.Must(internet.RegisterTransportDialer(protocolName, Dial))
}

func Dial(ctx context.Context, dest net.Destination, streamSettings *internet.MemoryStreamConfig) (stat.Connection, error) {
	tlsConfig := tls.ConfigFromStreamSettings(streamSettings)
	realityConfig := reality.ConfigFromStreamSettings(streamSettings)

	httpVersion := decideHTTPVersion(tlsConfig, realityConfig)
	if httpVersion == "3" {
		dest.Network = net.Network_UDP
	}

	if streamSettings == nil || dest.Address == nil {
		return nil, errors.New("missing XHTTP settings or address")
	}
	transportConfiguration, ok := streamSettings.ProtocolSettings.(*Config)
	if !ok || transportConfiguration == nil {
		return nil, errors.New("invalid XHTTP settings")
	}
	var requestURL url.URL

	if tlsConfig != nil || realityConfig != nil {
		requestURL.Scheme = "https"
	} else {
		requestURL.Scheme = "http"
	}
	requestURL.Host = transportConfiguration.Host
	if requestURL.Host == "" && tlsConfig != nil {
		requestURL.Host = tlsConfig.ServerName
	}
	if requestURL.Host == "" && realityConfig != nil {
		requestURL.Host = realityConfig.ServerName
	}
	if requestURL.Host == "" {
		requestURL.Host = dest.Address.String()
	}
	if browser_dialer.HasBrowserDialer() && realityConfig == nil {
		// For Browser Dialer's optimized IP and non-standard port
		if !(requestURL.Scheme == "http" && dest.Port == 80) && !(requestURL.Scheme == "https" && dest.Port == 443) {
			requestURL.Host += ":" + dest.Port.String()
		}
	}

	requestURL.Path = transportConfiguration.GetNormalizedPath()
	requestURL.RawQuery = transportConfiguration.GetNormalizedQuery()

	mode := transportConfiguration.Mode
	if mode == "" || mode == "auto" {
		mode = "packet-up"
		if realityConfig != nil {
			mode = "stream-one"
			if transportConfiguration.DownloadSettings != nil {
				mode = "stream-up"
			}
		}
	}

	sessionId := ""
	if mode != "stream-one" {
		sessionId = transportConfiguration.GenerateSessionID()
	}

	errors.LogInfo(ctx, fmt.Sprintf("XHTTP is dialing to %s, mode %s, HTTP version %s, host %s", dest, mode, httpVersion, requestURL.Host))

	d, ok := streamSettings.AcquireTransport(newDialState).(*dialState)
	if !ok {
		return nil, errors.New("XHTTP outbound closed")
	}

	separate := transportConfiguration.DownloadSettings != nil
	if mode == "stream-one" && separate {
		return nil, errors.New("stream-one cannot use downloadSettings")
	}
	httpClient, xmuxClient, err := d.acquire(ctx, dest, streamSettings, !separate || mode == "stream-up")
	if err != nil {
		return nil, err
	}
	requestURL2 := requestURL
	httpClient2 := httpClient
	xmuxClient2 := xmuxClient
	var uploadStream io.ReadCloser
	var releaseOnce sync.Once
	writerOwnsSlot := false
	release := func() {
		releaseOnce.Do(func() {
			if uploadStream != nil {
				_ = uploadStream.Close()
			}
			if xmuxClient != nil && !writerOwnsSlot {
				xmuxClient.DoneRunning()
			}
			if xmuxClient2 != nil && xmuxClient2 != xmuxClient {
				xmuxClient2.DoneRunning()
			}
		})
	}
	var connected bool
	defer func() {
		if !connected {
			release()
		}
	}()
	if transportConfiguration.DownloadSettings != nil {
		memory2, err := streamSettings.DownloadStream(ctx, transportConfiguration.DownloadSettings)
		if err != nil {
			return nil, err
		}
		if memory2 == nil || memory2.Destination == nil || memory2.Destination.Address == nil || memory2.Destination.Port == 0 {
			return nil, errors.New("XHTTP download address and port required")
		}
		config2, ok := memory2.ProtocolSettings.(*Config)
		if !ok || config2 == nil {
			return nil, errors.New("invalid XHTTP download stream")
		}
		dest2 := *memory2.Destination
		tlsConfig2 := tls.ConfigFromStreamSettings(memory2)
		realityConfig2 := reality.ConfigFromStreamSettings(memory2)
		httpVersion2 := decideHTTPVersion(tlsConfig2, realityConfig2)
		if httpVersion2 == "3" {
			dest2.Network = net.Network_UDP
		}
		if tlsConfig2 != nil || realityConfig2 != nil {
			requestURL2.Scheme = "https"
		} else {
			requestURL2.Scheme = "http"
		}
		requestURL2.Host = config2.Host
		if requestURL2.Host == "" && tlsConfig2 != nil {
			requestURL2.Host = tlsConfig2.ServerName
		}
		if requestURL2.Host == "" && realityConfig2 != nil {
			requestURL2.Host = realityConfig2.ServerName
		}
		if requestURL2.Host == "" {
			requestURL2.Host = dest2.Address.String()
		}
		if browser_dialer.HasBrowserDialer() && realityConfig2 == nil {
			// For Browser Dialer's optimized IP and non-standard port
			if !(requestURL2.Scheme == "http" && dest2.Port == 80) && !(requestURL2.Scheme == "https" && dest2.Port == 443) {
				requestURL2.Host += ":" + dest2.Port.String()
			}
		}
		requestURL2.Path = config2.GetNormalizedPath()
		requestURL2.RawQuery = config2.GetNormalizedQuery()
		httpClient2, xmuxClient2, err = d.acquire(ctx, dest2, memory2, true)
		if err != nil {
			return nil, err
		}
		errors.LogInfo(ctx, fmt.Sprintf("XHTTP is downloading from %s, mode %s, HTTP version %s, host %s", dest2, "stream-down", httpVersion2, requestURL2.Host))
	}

	if !separate && mode == "stream-up" && !d.reserve(xmuxClient) {
		// A one-request carrier cannot serve both HTTP streams.
		httpClient, xmuxClient, err = d.acquire(ctx, dest, streamSettings, true)
		if err != nil {
			return nil, err
		}
	}
	conn := splitConn{onClose: release}
	if mode == "stream-one" {
		reader, writer := io.Pipe()
		conn.writer = writer
		conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, false)
		if err != nil {
			_ = reader.Close()
			_ = writer.Close()
			return nil, err
		}
		connected = true
		return &conn, nil
	}
	conn.reader, conn.remoteAddr, conn.localAddr, err = httpClient2.OpenStream(ctx, requestURL2.String(), sessionId, nil, false)
	if err != nil {
		return nil, err
	}
	if mode == "stream-up" {
		reader, writer := io.Pipe()
		conn.writer = writer
		uploadStream, _, _, err = httpClient.OpenStream(ctx, requestURL.String(), sessionId, reader, true)
		if err != nil {
			_ = reader.Close()
			_ = conn.Close()
			return nil, err
		}
		connected = true
		return &conn, nil
	}

	scMaxEachPostBytes := transportConfiguration.GetNormalizedScMaxEachPostBytes()
	scMinPostsIntervalMs := transportConfiguration.GetNormalizedScMinPostsIntervalMs()

	if scMaxEachPostBytes.From <= 0 {
		_ = conn.reader.Close()
		return nil, errors.New("scMaxEachPostBytes should be positive")
	}

	maxUploadSize := scMaxEachPostBytes.rand()
	// WithSizeLimit(0) will still allow single bytes to pass, and a lot of
	// code relies on this behavior. Subtract 1 so that together with
	// uploadWriter wrapper, exact size limits can be enforced
	// uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(maxUploadSize - 1))
	uploadPipeReader, uploadPipeWriter := pipe.New(pipe.WithSizeLimit(max(0, maxUploadSize-buf.Size)))

	conn.writer = uploadWriter{
		uploadPipeWriter,
		maxUploadSize,
	}

	// A separate upload leg transfers its logical slot to the writer. For a
	// shared carrier the download keeps the slot and the writer takes a hold.
	writerOwnsSlot = separate
	if !writerOwnsSlot {
		xmuxClient.holdUpload()
	}
	stop := context.AfterFunc(d.ctx, func() { uploadPipeReader.Interrupt() })
	go func() {
		defer stop()
		var seq int64
		var lastWrite time.Time

		dynamicHTTPClient := httpClient
		dynamicXmuxClient := xmuxClient
		owns := writerOwnsSlot
		drop := func() {
			if dynamicXmuxClient == nil {
				return
			}
			if owns {
				dynamicXmuxClient.DoneRunning()
			} else {
				dynamicXmuxClient.releaseUpload()
			}
			dynamicXmuxClient = nil
		}
		defer drop()
		for {
			// by offloading the uploads into a buffered pipe, multiple conn.Write
			// calls get automatically batched together into larger POST requests.
			// without batching, bandwidth is extremely limited.
			remainder, err := uploadPipeReader.ReadMultiBuffer()
			if err != nil {
				break
			}

			doSplit := atomic.Bool{}
			for doSplit.Store(true); doSplit.Load(); {
				var chunk buf.MultiBuffer
				remainder, chunk = buf.SplitSize(remainder, maxUploadSize)
				if chunk.IsEmpty() {
					break
				}

				wroteRequest := done.New()

				ctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
					WroteRequest: func(httptrace.WroteRequestInfo) {
						wroteRequest.Close()
					},
				})

				seqStr := strconv.FormatInt(seq, 10)
				seq += 1

				if scMinPostsIntervalMs.From > 0 {
					if wait := time.Duration(scMinPostsIntervalMs.rand())*time.Millisecond - time.Since(lastWrite); wait > 0 {
						select {
						case <-time.After(wait):
						case <-d.ctx.Done():
							buf.ReleaseMulti(chunk)
							buf.ReleaseMulti(remainder)
							return
						}
					}
				}

				lastWrite = time.Now()

				if !d.reserve(dynamicXmuxClient) {
					drop()
					var err error
					// A completed Dial may have released its short-lived caller context.
					dynamicHTTPClient, dynamicXmuxClient, err = d.acquire(context.WithoutCancel(ctx), dest, streamSettings, true)
					if err != nil {
						buf.ReleaseMulti(chunk)
						buf.ReleaseMulti(remainder)
						uploadPipeReader.Interrupt()
						return
					}
					owns = true
				}
				dynamicXmuxClient.holdUpload()
				go func(hClient DialerClient, held *XmuxClient) {
					defer held.releaseUpload()
					err := hClient.PostPacket(
						ctx,
						requestURL.String(),
						sessionId,
						seqStr,
						chunk,
					)
					wroteRequest.Close()
					if err != nil {
						errors.LogInfoInner(ctx, err, "failed to send upload")
						uploadPipeReader.Interrupt()
						doSplit.Store(false)
					}
				}(dynamicHTTPClient, dynamicXmuxClient)

				if _, ok := dynamicHTTPClient.(*DefaultDialerClient); ok {
					<-wroteRequest.Wait()
				}
			}
			buf.ReleaseMulti(remainder)
		}
	}()

	connected = true
	return &conn, nil
}

// A wrapper around pipe that ensures the size limit is exactly honored.
//
// The MultiBuffer pipe accepts any single WriteMultiBuffer call even if that
// single MultiBuffer exceeds the size limit, and then starts blocking on the
// next WriteMultiBuffer call. This means that ReadMultiBuffer can return more
// bytes than the size limit. We work around this by splitting a potentially
// too large write up into multiple.
type uploadWriter struct {
	*pipe.Writer
	maxLen int32
}

func (w uploadWriter) Write(b []byte) (int, error) {
	/*
		capacity := int(w.maxLen - w.Len())
		if capacity > 0 && capacity < len(b) {
			b = b[:capacity]
		}
	*/

	buffer := buf.MultiBufferContainer{}
	common.Must2(buffer.Write(b))

	var writed int
	for _, buff := range buffer.MultiBuffer {
		n := int(buff.Len())
		err := w.WriteMultiBuffer(buf.MultiBuffer{buff})
		if err != nil {
			return writed, err
		}
		writed += n
	}
	return writed, nil
}
