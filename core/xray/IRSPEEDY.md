# IRSPEEDY Windows transport module

The desktop Builder reads this local module through the relative replacement in
`core/server/go.mod`. Check out the complete repository before generating the
desktop RPC bindings. No published Xray binary or independent module checkout
is required.

The source baseline is the existing Throne fork
`github.com/throneproj/xray-core v1.251015.1-0.20261101081745-1c6eb7771c4d`
with the module checksum recorded in `core/server/go.sum`. The tree includes
runtime sources, protobuf definitions and Go bindings, licenses, embedded HTML,
and the transport and MUX test dependencies. Upstream CI, packaging, unrelated
scenarios and test assets are omitted. See [LICENSE](LICENSE).

The transport contract follows Throne Desktop 1.5.0
(`b9d36f308872e0772bc337edc1c3743613ba856b`) and its Xray revision
`6347fce92e090e43b877f8e2fc38e35c08456a6c`. Keep the desktop fork's DNS,
egress wiring, lifecycle and selector in place when updating this tree.

* VLESS and VMess accept per-outbound `settings.multiplex`. The legacy
  top-level form remains available for older callers. Supplying both is an error.
  Each enabled worker retires before its 16-bit session IDs wrap.
* Each XHTTP outbound owns the HTTP clients for its upload and download legs.
  Counters and lifetime limits apply to the corresponding leg. The download
  stream is decoded once. A missing download XMUX uses Xray defaults.
* A route update drops live carriers, including HTTP/3 sockets. Ordinary reuse
  retirement drains active requests. Closing an outbound prevents new dials.

## Checks

From `core/server` with the usual Builder RPC bindings generated, run

```sh
go test -mod=readonly -tags with_quic -race -count=1 \
  github.com/xtls/xray-core/transport/internet/splithttp \
  github.com/xtls/xray-core/transport/internet \
  github.com/xtls/xray-core/common/mux \
  github.com/xtls/xray-core/app/proxyman/outbound \
  ./internal/xray ./internal/autoselector
```

For the cross-repository generator check set `IRSPEEDY_TRANSPORT_FIXTURES`
to a temporary absolute directory, run the Windows `tests/XhttpHeaderChecks`
generator there as described in its README, then run the checks above with the
same environment variable. The fixture check skips when that variable is unset.
Never commit generated connection profiles.
