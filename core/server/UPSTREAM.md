# Custom desktop Core upstream baseline

## Windows main Pool probing

Windows sets the selected-member watch to 300 seconds. Failed dials and
failed watch probes can request an immediate active sweep at most once per
120 seconds. Initial checks, network changes, and explicit full rechecks
for outage verification bypass this limit.

For the main Healthy Round Robin selector configured with
`http://www.gstatic.com/generate_204`, require HTTP 204 on a HEAD request.
On failure, immediately try `http://cp.cloudflare.com/generate_204` through
the same member. Each destination uses a separate probe socket. Existing
connections stay open. The primary gets up to three of the five seconds,
leaving at least two for the fallback unless the parent is cancelled.
Report a single sample using the successful request's latency. If both
attempts fail, the normal network and exhaustion checks still apply.
Custom URLs and the separate AI selector keep their existing behavior.

## Windows 1.4.173

The dependency baseline is [Throne Desktop 1.5.0](https://github.com/throneproj/Throne/tree/1.5.0/core)
at `b9d36f308872e0772bc337edc1c3743613ba856b`. Use Go 1.27 and regenerate
the existing ProtoRPC bindings before compiling the desktop Core.

| Module | Version | Active Throne fork revision |
| --- | --- | --- |
| sing-box | v1.15.0-beta.6 | 7d5e7e22a5df |
| Xray | 26.12.22 | 6347fce92e09 |

The module replacements and checksums for both engines match the release.
Xray now supplies per-instance VLESS and VMess multiplexing and XHTTP XMUX.
The adapter accepts older single-server formats and preserves the custom
Hysteria2 transport, DNS readiness gate and member-level recovery. The old
`core/xray` source snapshot is outside the desktop module graph.

Healthy Round Robin still owns the main selector. During a requested full
sweep of an exhausted main Pool, a failed URL probe gets independent TLS
checks through that same member. A verified member can carry traffic while
the sweep finishes. The Windows worker decides whether to reconfigure the
same country after validating the full sweep and the live data path.

Rebuild all Windows Core slots before packaging. The required transport
marker in field 9 is `irspeedy-mux-xmux-v1-pool-v2`. The app and build-time
archive check both require this version. Never overwrite the replacement
directives in the Builder. Keep the sing-box version flag and the existing
Desktop ProtoRPC generation steps.

## Historical dependency changes

## Core changes from beta.6 to 1.4.0

The official tags differ under `core/` only in `go.mod` and `go.sum`.
This port applies those dependency changes to `core/server`: sing-box
`6bc5c846150e` carries the WARP MASQUE change, and uTLS `f0ae7792aa1d`
fixes key-share selection for fingerprints with a secondary classical share.
The Xray pin remains `1c6eb7771c4d`, which already includes the XHTTP cleanup
fix in the beta.6 port.

The existing desktop RPC transport, scoped Box lifecycle, custom DNS race,
Pool routing and recovery, and Hysteria2 integration stay on the custom
implementation described below. The builder's source layout and feature tags
are preserved.

## Ported from 1.3.1 to 1.4.0-beta.6

- Updated upstream dependency pins: sing-box f25a530dc468 (required version
  v1.15.0-alpha.13), Xray 1c6eb7771c4d, sing e3e392877db8, sing-tun and
  wireguard-go e11787583013. Desktop-only Hysteria core/extras v2.12.3,
  apernet/quic-go 73339f7edbb9, Cobra and the local ProtoRPC replacement remain.
- Ported the scoped Box lifecycle/reference manager and refreshed the copied
  native DNS client/router while retaining provider-owned race caches and diagnostics.
- Adapted composite DNS transports and the custom round-robin selector to the
  new lifecycle/group interfaces. Routed connections still dial through the
  custom pool; ordinary rotation retains live connections and offline guards.
- Ported Xray gate port reservation, fresh-port recycling, startup cooldown and
  instance restart fixes, retaining custom Hysteria constructors and DNS setup.
- Mapped upstream's multi-path process owner to the existing single-path RPC.
- Native DNSTT/VayDNS and MasterDNS constructors are registered by the updated
  sing-box dependency; configuration and invalid-key checks cover their registration.
  This does not add link import, UI, XDNS sidecars or new RPCs to IRSPEEDY-WIN.

## Preserved

- ProtoRPC schemas, transport, probe mode and parent-process lifecycle.
- Custom Hysteria core/extras v2.12.3, Gecko packet adapter fix, Xray integration,
  diagnostics, custom DNS, and existing GUI/configuration behavior.
- Existing desktop directory layout consumed by the automatic Windows builder.

The upstream app's IPC/framing, privilege-response fields, new guard process,
scanner/headless RPCs, mobile bindings and GUI/config-generation changes are not
part of this desktop core-only port. The existing RPC schemas, build identity,
parent checks and Windows DNS monitor remain intact. No workflow or builder
configuration is changed. The custom pool's health/ranking/recovery algorithm
is retained, rather than replaced by the upstream selector's newer policy.

Modern Core/GUI packaging must copy libcronet.dll from the selected
github.com/sagernet/cronet-go/lib/windows_amd64 module, matching the new binding,
instead of downloading an unrelated latest DLL. SGuard excludes Cronet.

The Core working branch is `agent/core-startup-diagnostics-fix`. The existing
Windows builder fetches `update/fc668b60-core-only-1.3.0-beta.1` from Throne-G.
Rebuild the native Core payloads with that builder, then package SGuard32/64 and
SGuard7 variants using their existing feature sets. IRSPEEDY-WIN's runtime source
and version are unchanged; its native-test overlay is adapted to the new lifecycle.
Its Codegraph does not map this repository's Go internals.

## Validation of the beta.6 port

- Passed: focused Core tests with `-race -tags with_quic`, including the root
  ProtoRPC/metadata tests, DNS client/race/probe, Box, pool/recovery, diagnostics
  and custom Xray/Hysteria tests. The existing DNS Regression Guard test and vet
  commands also pass without QUIC tags.
- Passed: the current Windows app's 111 DNS configuration checks, then their
  generated fixtures through the actual Core tests and HTTP/SOCKS IPv4 policy overlay.
- Passed: Windows amd64 modern (including purego/Naive, OpenVPN/OpenConnect)
  and 386 Core cross-builds with Go 1.27.2; Windows DNS and Xray resolver test
  executables cross-compile. These are compile checks, not Windows execution.
- Blocked locally: two xraydns integration fixtures need a netlink socket;
  this host denies AF_NETLINK/NETLINK_ROUTE with EPERM before Box startup.
  Assertions were not removed or skipped. Windows runtime, patched Windows 7
  toolchain builds, packaged payload/Single-file app and live VPN are Not Run.
