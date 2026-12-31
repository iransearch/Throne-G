# Legacy Windows transport snapshot

This nested module records the 1.4.170 transport backport. The desktop
module now uses the Throne 1.5.0 Xray dependency directly. See the
[current Core pins and packaging requirements](../server/UPSTREAM.md).

The historical source is based on `github.com/throneproj/xray-core` at
`1c6eb7771c4d`. Its source and [license](LICENSE) remain here for reference.
Run current transport checks from `core/server` with the RPC bindings generated.

```sh
go test -mod=readonly -tags with_quic -race -count=1 ./internal/xray ./internal/autoselector
```

Set `IRSPEEDY_TRANSPORT_FIXTURES` to the disposable output directory of the
Windows `tests/XhttpHeaderChecks` generator for the cross-repository tests.
Never commit generated connection profiles.
