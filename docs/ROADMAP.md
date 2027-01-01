# taildock — Roadmap

## Where things stand

- **Current baseline:** v0.1 scaffolded in `cmd/taildock/main.go` (migrated as-is from the initial single-file prototype).
- **Next up:** Pass 1 (Core Hardening, Audit Fixes & Package Architecture).

### Binary Size Baseline & Budget

Measured on `tailscale.com v1.106.8` (`windows/amd64`, `CGO_ENABLED=0`):

| Build configuration | Size (MB) | Delta vs. baseline | Notes |
|---|---:|---:|---|
| Standard dev build | 31.49 | baseline | Debug symbols + unused Tailscale modules |
| Stripped (`-ldflags="-s -w"`) | 21.88 | -30.5% | Same runtime behavior |
| Slim (`-Slim`: stripped + `ts_omit_*` tags) | 17.20 | -45.4% | Drops webclient, AWS/Kube/BGP/Drive/SSH/Taildrop/TPM/logtail/Linux subsystems; keeps WireGuard, direct UDP NAT traversal, MagicDNS, GRO, system-proxy fallback, netmap cache, exit nodes |

**Size budget:** Slim Windows release binaries should stay **under 20 MB** through Passes 1–4 (including embedded dashboard assets and zero-CGo Windows tray).

## Gates

Before marking any pass complete, all of the following must pass with zero warnings and zero skipped tests:

```powershell
go vet ./...
go test ./...
.\scripts\build.ps1 -Slim
```

(On platforms with CGO/race detector available, also run `go test -race ./...`.)

---

### Pass 0: Repository Scaffold & v1 Baseline [Completed]

| # | Task | Effort |
|:---|:---|:---:|
| 0.1 | Initialize `E:\Rayan\Code\Repos\taildock` (`github.com/rvyyv-n/taildock`) with Go module, MIT license, `.gitignore`, `.gitattributes`, `.editorconfig` | S |
| 0.2 | Migrate v1 prototype as-is to `cmd/taildock/main.go` | S |
| 0.3 | Add `scripts/build.ps1` and `scripts/build.sh` with standard and `-Slim` (`ts_omit_*` + `-s -w`) build modes | S |
| 0.4 | Write `README.md`, `AGENTS.md`, `t3.json`, `docs/DECISIONS.md`, and `docs/ROADMAP.md` | S |

**Pass 0 means:** Clean, buildable baseline repository with reproducible ~17.2 MB slim builds and a documented roadmap.

---

### Pass 1: Core Hardening, Audit Fixes & Package Architecture [Pending]

*Depends on: Pass 0.* Addresses every High, Medium, Low/Privacy, and Performance finding from the v0.1 audit and splits the prototype into testable `internal/` packages.

| # | Task | Audit Priority | Effort |
|:---|:---|:---:|:---:|
| 1.1 | Refactor into `internal/config`, `internal/forward`, `internal/proxy`, `internal/node`, and `internal/lock` with clean interfaces | Foundation | M |
| 1.2 | **Loopback safety:** normalize shorthand `:port` to `127.0.0.1:port` across `-http`, `-tcp`, and `-proxy` so Wi-Fi/LAN exposure cannot happen accidentally; print a loud warning on explicit non-loopback binds | High | S |
| 1.3 | **Reverse proxy redirects & cookies:** add `ModifyResponse` on `-http` to rewrite same-origin `Location` headers back to the local listen address and strip mismatched `Set-Cookie` `Domain` attributes | High | M |
| 1.4 | **Fix `-verbose` inversion:** wire `srv.Logf = log.Printf` when `-verbose` is set and leave `nil` otherwise | High | S |
| 1.5 | **Exclusive state-dir lockfile (`internal/lock`):** prevent two instances from sharing one state directory and kicking each other off the Tailscale control server | Medium | S |
| 1.6 | **Graceful shutdown & connection teardown:** track HTTP servers and active `-tcp` / `CONNECT` connections in a wait group, cancel/close them on `SIGINT`/`SIGTERM`, wait for shutdown before exiting, and add exponential backoff on transient `Accept()` errors | Medium / Low | M |
| 1.7 | **Mapping parser & fail-fast validation:** fix `parseMapping` so URLs containing `=` in query strings don't mis-split without a local port prefix; validate all flags and pre-check/pre-bind local listeners *before* booting `tsnet` | Medium | S |
| 1.8 | **Plain-HTTP proxy hygiene:** strip RFC 9110 hop-by-hop headers (including `Connection`-nominated headers) and handle HTTP `101` upgrade responses cleanly on the non-CONNECT branch of `-proxy` | Medium | S |
| 1.9 | **HTTP transport pool & timeouts:** tune `http.Transport` (`MaxIdleConns: 100`, `MaxIdleConnsPerHost: 32`, `IdleConnTimeout: 90s`, `TLSHandshakeTimeout: 10s`, `ExpectContinueTimeout: 1s`) plus a 15s dial timeout on `-http` forwarding to eliminate parallel-request connection churn and hung requests to offline peers | Perf | S |
| 1.10 | **Telemetry suppression across dev & slim builds:** keep `ts_omit_logtail` in slim builds and suppress `logtail` uploads in non-slim dev builds (default `TS_NO_LOGS_NO_SUPPORT` unless explicitly opted in), verifying no unwanted telemetry upload runs | Low / Privacy | S |
| 1.11 | **Unit test suite:** tests for mapping parser, loopback guard, redirect & cookie rewriting, hop-by-hop header stripping, HTTP/TCP forwarders, shutdown cleanup, and state lockfile | Gate | M |

**Pass 1 acceptance:** All v0.1 audit items resolved, `go vet ./...` and `go test ./...` green, slim binary stays < 18 MB, and parallel HTTP/WebSocket traffic (such as T3 Code) runs over pooled connections with clean Ctrl+C teardown.

---

### Pass 2: Dual SOCKS5+HTTP Mux, Saved Profiles & Diagnostics [Pending]

*Depends on: Pass 1.* Adds zero-dependency power features already available inside `tailscale.com`.

| # | Task | Effort |
|:---|:---|:---:|
| 2.1 | **Combined SOCKS5 + HTTP proxy on one port:** multiplex `tailscale.com/net/proxymux` + `tailscale.com/net/socks5` on `-proxy` with optional username/password auth (works for browsers, curl, and SSH `ProxyCommand`) | M |
| 2.2 | **Saved profiles & config file:** store named presets in `%LOCALAPPDATA%\taildock\config.json` (`-config`, `-profile <name>`, default profile auto-load, CLI flag overrides) | M |
| 2.3 | **Cleaner first-run login & browser launch:** deduplicate `tsnet`'s repeated 5-second auth URL spam, print the login URL cleanly once, and add `-open` to launch it automatically in the default browser | S |
| 2.4 | **Peer & latency diagnostics:** upgrade `-peers` to show direct UDP vs. DERP relay status, shared-from-another-tailnet badge, and OS; add `-ping <host>` using `LocalClient.Ping` | S |
| 2.5 | **Reverse sharing (`-expose`):** expose local services onto your tailnet (`-expose [remotePort=]127.0.0.1:localPort`, optional TLS via `srv.ListenTLS`) with zero admin rights | M |
| 2.6 | **Exit node support (`-exit-node <peer>`):** route outbound proxy traffic through a tailnet exit node via `LocalClient.EditPrefs` | S |
| 2.7 | **Tests:** unit & local integration tests for SOCKS5/HTTP multiplexing, profile loading/merging, peer/ping formatting, and reverse listener setup | M |

**Pass 2 acceptance:** Feature-complete zero-admin CLI supporting outbound HTTP/WS/TCP forwards, combined SOCKS5+HTTP proxy, reverse sharing, exit nodes, saved profiles, and direct-vs-DERP diagnostics.

---

### Pass 3: Embedded Local Dashboard & Live Control API [Pending] *(UI-heavy — design spec first)*

*Depends on: Pass 2.*

> **Design gate:** Before implementing UI code, prepare reference screens, design tokens, layout states (onboarding/login, connected dashboard, active tunnels, peer list, error/offline), and responsive rules.

| # | Task | Effort |
|:---|:---|:---:|
| 3.1 | Runtime tunnel manager (`internal/manager`): add, edit, start, stop, and persist `-http`, `-tcp`, `-expose`, and `-proxy` rules live without restarting `tsnet` | M |
| 3.2 | Localhost-only JSON control API (`127.0.0.1:<ui-port>`) protected by `Host`/`Origin` checks and per-session token (CSRF and DNS-rebinding resistant) | M |
| 3.3 | Lightweight embedded web UI (`//go:embed`, zero Electron/external runtime): login flow, peer browser with live direct/DERP latency, one-click tunnel creation, exit-node selector, live traffic/error log | L |
| 3.4 | Verification: control API unit tests + browser visual QA in light/dark themes and narrow/desktop viewports | M |

**Pass 3 acceptance:** Single portable binary serves a localhost dashboard for managing login, peers, and tunnels visually while preserving full headless CLI mode; slim binary stays under 20 MB.

---

### Pass 4: Windows System Tray, Optional PAC Auto-Routing & Portable Lifecycle [Pending]

*Depends on: Pass 3.*

| # | Task | Effort |
|:---|:---|:---:|
| 4.1 | Zero-CGo Windows system tray icon (status indicator, open dashboard, quick toggle saved tunnels/proxy, quit) with clean fallback on headless runs (`-no-tray`) | M |
| 4.2 | Optional per-user PAC auto-routing (`http://127.0.0.1:<port>/proxy.pac` + `HKCU\...\Internet Settings\AutoConfigURL`) routing `*.ts.net` and `100.64.0.0/10` through `taildock` while keeping all other traffic `DIRECT` | M |
| 4.3 | Crash-safe PAC backup & restore: persist original `AutoConfigURL`, restore on graceful exit / `WM_ENDSESSION`, auto-recover stale `taildock` entries on next start, and detect Group Policy lockouts cleanly | M |
| 4.4 | Optional user-scope autostart (`shell:startup` shortcut toggle, zero admin) and single-instance handoff (second launch opens/focuses dashboard) | S |
| 4.5 | Tests for PAC script generation, backup/restore state machine, and single-instance handoff | S |

**Pass 4 acceptance:** Portable zero-admin Windows tray companion where browsers and Electron apps (including T3 Code) can optionally resolve `*.ts.net` and `100.x.y.z` directly without manual port forwarding, with verified clean proxy restoration on exit or crash.

---

### Pass 5: Cross-Platform Packaging, CI & Release Pipeline [Pending]

*Depends on: Pass 4.*

| # | Task | Effort |
|:---|:---|:---:|
| 5.1 | GitHub Actions CI workflow (`go vet`, `go test`, slim cross-builds for Windows/macOS/Linux `amd64` + `arm64`, binary size budget check) | S |
| 5.2 | Tag-driven GitHub Releases workflow attaching portable binaries, SHA-256 checksums, and build version metadata (`-ldflags -X`) | S |
| 5.3 | Complete user documentation: quickstart, T3 Code / SSH / browser setup guides, corporate/SmartScreen FAQ, and troubleshooting | S |

**Pass 5 acceptance:** Public-ready open-source project with automated CI, reproducible cross-platform releases, and clear user documentation.
