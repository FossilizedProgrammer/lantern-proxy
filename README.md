# lantern-proxy

Command-line client for Lantern that runs the engine as a local **SOCKS5 + HTTP
proxy** and never creates a VPN/TUN device. It is the `novpn` build profile of
the Lantern client, extracted from the Flutter app tree as a standalone Go
module.

The tunnel reaches Lantern's own free servers; no account or sign-in is needed.

```
lantern-proxy
SOCKS5 proxy: 127.0.0.1:18071
HTTP proxy:   127.0.0.1:18070
Server:       auto
```

## Build

```bash
./build.sh          # linux + windows, output in dist/
./build.sh linux    # linux/amd64 and linux/arm64 only
```

Linux needs a C toolchain because radiance's CNAME resolver is cgo-only.
Windows builds with `CGO_ENABLED=0`.

Equivalently:

```bash
go build -tags with_gvisor,with_quic,with_wireguard,with_utls,with_grpc,novpn \
  -trimpath -ldflags "-s -w -X main.version=dev" \
  -o dist/lantern-proxy ./cmd/lantern-proxy
```

The `novpn` tag is mandatory: without it radiance builds its TUN inbound and
the binary refuses to start.

Prebuilt binaries are produced on GitHub's runners: push a tag (for example
`git tag v1.0.0 && git push origin v1.0.0`) and
`.github/workflows/release.yml` builds all four targets and attaches them to
the release. The same workflow can be run manually (`workflow_dispatch`) to
verify the build without publishing a release.

## Usage

```bash
lantern-proxy                          # auto-select a server, start both proxies
lantern-proxy --select ams             # pin a server by (part of) its tag
lantern-proxy --list-servers           # print the offered servers and exit
lantern-proxy --speed-test             # reachability test, fastest first, then exit
lantern-proxy --upstream socks5://127.0.0.1:1080
```

| Flag | Default | Meaning |
| --- | --- | --- |
| `--listen` | `127.0.0.1` | local address for both listeners |
| `--socks` | `18071` | SOCKS5 port, or `host:port` |
| `--http` | `18070` | HTTP proxy port, or `host:port` |
| `--select` | `auto` | server to pin: full tag or any part matching one server |
| `--upstream` | – | reach Lantern's servers through `socks5://` or `http(s)://` proxy |
| `--data-path` | `~/.config/lantern-proxy` | account and config data |
| `--log-path` | `~/.cache/lantern-proxy/logs` | log directory |
| `--log-level` | `info` | trace, debug, info, warn or error |
| `--list-servers` | | list servers and exit |
| `--speed-test` | | test servers, list reachable ones fastest first, exit |
| `--version` | | print version and exit |

`--list-servers` and `--speed-test` work while a proxy instance is running.

## Layout

```
cmd/lantern-proxy/      main package: flags, tunnel lifecycle, server listing
internal/localproxy/    HTTP proxy port, forwards through the SOCKS inbound
third_party/radiance/   fork of radiance with the novpn inbound and
                        RADIANCE_UPSTREAM_PROXY support (go.mod replace)
```

`third_party/radiance` is not optional: `go.mod` replaces
`github.com/getlantern/radiance` with it, and the upstream-proxy flag only
exists in this fork.

## License

GPL-3.0, inherited from Lantern — see `LICENSE`. Not affiliated with Lantern
or its maintainers.
