# taildock — Roadmap

## Where things stand

- **Current baseline:** v0.1 scaffolded in `cmd/taildock/main.go` (migrated as-is from the initial single-file prototype).
- **Verified binary size benchmark:** standard build `31.49 MB` → stripped (`-s -w`) `21.88 MB` → stripped + `ts_omit_*` modular build tags `17.20 MB` (-45.4%, also disables `logtail` telemetry).
- **Next up:** Pass 1 (Core Hardening, Audit Fixes & Package Architecture).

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

Addresses every finding from the initial v1 audit and splits the single file into clean testable packages under `internal/`.

| # | Task | Effort |
|:---|:---|:---:|
| 1.1 | Refactor into `internal/config`, `internal/forward`, `internal/proxy`, `internal/node`, and `internal/lock` with clean interfaces | M |
| 1.2 | Fix loopback safety: normalize `:port` to `127.0.0.1:port` across `-http`, `-tcp`, and `-proxy`; print loud warning on explicit non-loopback binds | S |
| 1.3 | Fix `parseMapping` so URLs containing `=` in query strings do not mis-split when no local port prefix is provided; validate all mappings and pre-bind/check ports before `tsnet` startup | S |
| 1.4 | Fix `-verbose` logger inversion (`srv.Logf = log.Printf` when `-verbose`, `nil` otherwise) | S |
| 1.5 | Upgrade `-http` reverse proxy: add `ModifyResponse` to rewrite same-origin `Location` redirects to the local address and strip mismatched `Set-Cookie` `Domain` attributes; configure HTTP transport pool (`MaxIdleConns: 100`, `MaxIdleConnsPerHost: 32`, `IdleConnTimeout: 90s`, `TLSHandshakeTimeout: 10s`, `ExpectContinueTimeout: 1s`) and 15s dial timeout | M |
| 1.6 | Harden plain-HTTP proxy path: strip RFC 9110 hop-by-hop headers (including `Connection`-nominated headers) and support HTTP `101` upgrade responses cleanly | S |
| 1.7 | Fix graceful shutdown & connection lifecycle: track HTTP servers and active TCP/`CONNECT` connections with a wait group, cancel/close on `SIGINT`/`SIGTERM`, and add exponential backoff on transient `Accept()` errors | M |
| 1.8 | Add exclusive state-directory lockfile (`internal/lock`) so two `taildock` instances cannot fight over the same Tailscale node state | S |
| 1.9 | Unit tests covering mapping parser, loopback guard, redirect & cookie rewriting, hop-by-hop header stripping, TCP/HTTP forwarders, shutdown cleanup, and state lockfile | M |

**Pass 1 means:** All v1 audit bugs eliminated, fast pooled HTTP/WS forwarding for apps like T3 Code, safe loopback defaults, crash-free shutdown, and solid unit test coverage.

---

### Pass 2: Dual SOCKS5+HTTP Mux, Saved Profiles & Diagnostics [Pending]

| # | Task | Effort |
|:---|:---|:---:|
| 2.1 | Multiplex SOCKS5 + HTTP proxy on one local port using `tailscale.com/net/proxymux` and `tailscale.com/net/socks5` (with optional username/password auth) | M |
| 2.2 | Add saved profiles in `%LOCALAPPDATA%\taildock\config.json` (`-config`, `-profile <name>`, default profile auto-load, CLI overrides) | M |
| 2.3 | Clean first-run onboarding: deduplicate `tsnet`'s repeated 5s auth URL logs and add `-open` flag to launch the login URL in the default browser | S |
| 2.4 | Upgrade `-peers` (show direct UDP vs. DERP relay, shared-in peer indicator, OS) and add `-ping <host>` diagnostics via `LocalClient.Ping` | S |
| 2.5 | Add reverse sharing (`-expose [remotePort=]127.0.0.1:localPort`, optional TLS via `srv.ListenTLS`) so peers can reach local services on this machine | M |
| 2.6 | Add `-exit-node <peer>` support via `LocalClient.EditPrefs` for routing outbound proxy traffic through a tailnet exit node | S |
| 2.7 | Unit & integration tests for SOCKS5/HTTP mux, config profile merging, and peer formatting | M |

**Pass 2 means:** Feature-complete power-user CLI covering inbound forwards, outbound SOCKS5+HTTP proxy, reverse sharing, exit nodes, saved profiles, and connection diagnostics.

---

### Pass 3: Embedded Local Dashboard & Live Control API [Pending] *(UI-heavy — design spec first)*

> **Design gate:** Before implementing UI code, prepare visual design tokens, layout states (onboarding/login, connected dashboard, active tunnels, peer list, error/offline), and responsive rules.

| # | Task | Effort |
|:---|:---|:---:|
| 3.1 | Runtime tunnel manager (`internal/manager`): add, edit, start, stop, and persist `-http`, `-tcp`, `-expose`, and `-proxy` rules live without restarting `tsnet` | M |
| 3.2 | Localhost-only JSON control API (`127.0.0.1:<ui-port>`) protected by Origin/Host checks and per-session token (CSRF/DNS-rebinding resistant) | M |
| 3.3 | Lightweight embedded web UI (`//go:embed`, zero external runtime/Electron): login flow, peer browser with live direct/DERP latency, one-click tunnel creation, exit-node selector, live traffic/error log | L |
| 3.4 | API & UI verification tests (unit tests for control API + browser QA in dark/light modes and narrow/desktop viewports) | M |

**Pass 3 means:** Single portable binary serves a polished localhost dashboard for managing tunnels, peers, and login visually while keeping full headless CLI compatibility.

---

### Pass 4: Windows System Tray, Optional PAC Auto-Routing & Portable Lifecycle [Pending]

| # | Task | Effort |
|:---|:---|:---:|
| 4.1 | Zero-CGo Windows system tray icon (status indicator, open dashboard, quick toggle saved tunnels/proxy, quit) with clean fallback on headless runs (`-no-tray`) | M |
| 4.2 | Optional per-user PAC auto-routing (`http://127.0.0.1:<port>/proxy.pac` + `HKCU\...\Internet Settings\AutoConfigURL`) routing `*.ts.net` and `100.64.0.0/10` through `taildock` while keeping all other traffic `DIRECT` | M |
| 4.3 | Crash-safe PAC backup & restore: persist original `AutoConfigURL`, restore on graceful exit / `WM_ENDSESSION`, and auto-recover stale `taildock` entries on next start; detect Group Policy lockouts cleanly | M |
| 4.4 | Optional user-scope autostart (`shell:startup` shortcut toggle, zero admin) and single-instance handoff (second launch opens/focuses dashboard) | S |
| 4.5 | Tests for PAC script generation, backup/restore state machine, and single-instance handoff | S |

**Pass 4 means:** A true zero-admin portable Windows desktop companion where Chrome, Edge, VS Code, and Electron apps (including T3 Code) can optionally resolve `*.ts.net` and `100.x.y.z` directly without manual port-forwarding.

---

### Pass 5: Cross-Platform Packaging, CI & Release Pipeline [Pending]

| # | Task | Effort |
|:---|:---|:---:|
| 5.1 | GitHub Actions CI workflow (`go vet`, `go test`, slim cross-builds for Windows/macOS/Linux `amd64` + `arm64`) | S |
| 5.2 | Tag-driven GitHub Releases workflow attaching portable binaries, SHA-256 checksums, and build version metadata (`-ldflags -X`) | S |
| 5.3 | Complete user documentation: quickstart, T3 Code / SSH / browser setup guides, corporate/SmartScreen FAQ, and troubleshooting | S |

**Pass 5 means:** Public-ready open-source project with automated CI, reproducible cross-platform releases, and clear user documentation.
