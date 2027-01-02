# taildock — Roadmap

## Where things stand

- **Current baseline:** `v0.4` — Phases 0–3 (Passes 0–6) merged into main. The headless CLI and profiles now share a binary with opt-in live controls and an embedded dashboard.
- **Phase 4:** Passes 7 and 8 passed local verification. All five findings from the independent safety review have regression coverage and fixes. Native desktop checks remain open.
- **Phase 5:** Pass 9 passed a local release rehearsal. The [release guide](RELEASING.md) covers CI and publication. Hosted runs and the native checks above remain release gates.

### Binary Size Baseline & Guideline

Measured on `tailscale.com v1.106.8` (`windows/amd64`, `CGO_ENABLED=0`):

| Build configuration | Size (MiB) | Delta vs. baseline | Notes |
|---|---:|---:|---|
| Standard dev build (`v0.1`) | 31.49 | baseline | Debug symbols + unused Tailscale modules |
| Stripped (`v0.1`, `-ldflags="-s -w"`) | 21.88 | -30.5% | Same runtime behavior |
| Slim (`v0.1`, `-Slim`: stripped + `ts_omit_*` tags) | 17.20 | -45.4% | Drops webclient, AWS/Kube/BGP/Drive/SSH/Taildrop/TPM/logtail/Linux subsystems; keeps WireGuard, direct UDP NAT traversal, MagicDNS, GRO, system-proxy fallback, netmap cache, exit nodes |
| Slim (`v0.2`, Phase 1 complete) | 17.32 | -45.0% | +0.12 MB vs. `v0.1` slim; also verified on Linux (`go test -race`) |
| Slim (Pass 3) | 18.72 | -40.6% | +1.40 MiB vs. `v0.2` including ACME and the proxy mux |
| Slim (`v0.3`, Phase 2 complete) | 18.80 | -40.3% | +0.08 MiB for profiles, login and diagnostics |
| Slim (Pass 5) | 19.07 | -39.4% | Live management and authenticated JSON API |
| Slim (`v0.4`, Phase 3 complete) | 19.12 | -39.3% | +49.5 KiB from Pass 5 for the embedded dashboard and HTTP defaults |
| Slim (Pass 7) | 19.25 | -38.9% | Desktop sessions and native Windows tray |
| Slim (Pass 8) | 19.33 | -38.6% | +83.5 KiB from Pass 7 for automatic routing and recovery |
| Slim (Pass 9) | 19.33 | -38.6% | Windows amd64 release rehearsal with version metadata |

**Size guideline:** Slim builds stay lean by using `ts_omit_*` and low-dependency discipline, and every pass records its measured size to catch unexpected dependency bloat. Size targets are **soft sanity checks** — never hard ceilings that block useful features.

## Phases at a Glance

Work is organized into six logical **Phases** (shippable milestones `v0.1` through `v1.0`), each broken into 1–2 focused **Build Passes** (Passes 0–9) so every pass has a single responsibility, clear package ownership, and independent tests.

| Phase | Target | Passes | Status | Core Deliverable | Key Gates | Measured / Size Note |
|---|---:|---|:---:|---|---|---|
| **Phase 0: Foundation & Baseline** | `v0.1` | Pass 0 | Completed | Repo scaffold, v0.1 prototype, slim build scripts, ADRs | Baseline build | 17.20 MB |
| **Phase 1: Core Architecture & Hardening** | `v0.2` | Pass 1, Pass 2 | Completed | Modular `internal/` layout, all v0.1 audit fixes, loopback/lock safety, pooled transport, graceful teardown | Security & concurrency review | 17.32 MB |
| **Phase 2: Power-User Networking, Profiles & Diagnostics** | `v0.3` | Pass 3, Pass 4 | Completed | Dual SOCKS5+HTTP mux, `-expose`, `-exit-node`, `-preserve-host`, saved JSON profiles (Windows/Linux/macOS), clean login/log hygiene + `-open`, `-peers` & `-ping` | Slim TLS handshake verified | 18.80 MiB |
| **Phase 3: Live Control Plane & Embedded Dashboard** | `v0.4` | Pass 5, Pass 6 | Completed | Live runtime tunnel manager, hardened localhost JSON API, embedded `//go:embed` web UI (zero Electron) | API security review + UI design gate | 19.12 MiB |
| **Phase 4: Desktop Companion (Windows & Linux) & Optional Per-User PAC** | `v0.5` | Pass 7, Pass 8 | Verified locally | Windows & Linux tray and headless modes, opt-in profile activation at sign-in, network recovery, single-instance handoff, crash-safe opt-in per-user PAC | Independent safety review complete, native desktop checks pending | 19.33 MiB |
| **Phase 5: Cross-Platform CI, Releases & Documentation** | `v1.0` | Pass 9 | Verified locally | GitHub Actions CI + size reporting, tag-driven multi-arch GitHub Releases with checksums, Windows & Linux user guides | Hosted CI and native desktop checks pending | 19.33 MiB |

> **Scheduling note:** Phases execute linearly (`Phase 0 → 1 → 2 → 3 → 4 → 5`). Task `9.1` (GitHub Actions CI) has no dependency on Phases 2–4 and may optionally be pulled forward anytime after Pass 1.

## Verification Gates

Before marking any pass complete, all of the following must pass with zero warnings and zero skipped tests:

```powershell
go vet ./...
go test ./...
.\scripts\build.ps1 -Slim
```

- On Linux/macOS (or platforms with CGO/race detector available), also run `CGO_ENABLED=1 go test -race ./...`.
- Verify `CGO_ENABLED=0` cross-compilation for `GOOS=windows`, `GOOS=linux`, and `GOOS=darwin`.
- Record the slim binary size on each pass to watch for unexpected dependency bloat (soft check, not a hard ceiling).

---

## Phase 0: Foundation & Baseline [Completed] (`v0.1`)

*Goal:* Establish a clean, buildable repository with reproducible slim builds, core architectural decisions, and the working v0.1 baseline CLI.

### Pass 0: Repository Scaffold & v0.1 Baseline [Completed]

| # | Task | Effort |
|:---|:---|:---:|
| 0.1 | Initialize `github.com/rvyyv-n/taildock` with Go module, MIT license, `.gitignore`, `.gitattributes`, `.editorconfig` | S |
| 0.2 | Migrate v1 prototype as-is to `cmd/taildock/main.go` | S |
| 0.3 | Add `scripts/build.ps1` and `scripts/build.sh` with standard and `-Slim` (`ts_omit_*` + `-s -w`) build modes | S |
| 0.4 | Write `README.md`, `AGENTS.md`, `t3.json`, `docs/DECISIONS.md`, and `docs/ROADMAP.md` | S |

**Phase 0 exit:** Clean, buildable baseline repository with reproducible ~17.2 MB slim builds and documented ADRs.

---

## Phase 1: Core Architecture & Hardening [Completed] (`v0.2`)

*Depends on: Phase 0.*
*Goal:* Resolve every High, Medium, Low/Privacy, and Performance finding from the v0.1 audit and split the single-file prototype into clean, testable `internal/` packages.
*Size budget:* `< 18.0 MB` slim Windows binary (measured: `17.32 MB`).

### Pass 1: Package Architecture, Config/Loopback Safety & State Lock [Completed]

*Depends on: Pass 0.*
*Package ownership:* `cmd/taildock/`, `internal/config/`, `internal/lock/`, `internal/node/` (plus clean interfaces for `internal/forward/` and `internal/proxy/`).

| # | Task | Audit Priority | Effort |
|:---|:---|:---:|:---:|
| 1.1 | **Package architecture refactor:** split `cmd/taildock/main.go` into `internal/config`, `internal/forward`, `internal/proxy`, `internal/node`, and `internal/lock` with clean, testable interfaces | Foundation | M |
| 1.2 | **Loopback safety:** normalize shorthand `:port` to `127.0.0.1:port` across `-http`, `-tcp`, and `-proxy` so Wi-Fi/LAN exposure cannot happen accidentally; print a loud warning on explicit non-loopback binds | High | S |
| 1.3 | **Mapping parser & fail-fast validation:** fix `parseMapping` so URLs containing `=` in query strings don't mis-split without a local port prefix; validate all flags and pre-check/pre-bind local listeners *before* booting `tsnet` | Medium | S |
| 1.4 | **Fix `-verbose` inversion:** wire `srv.Logf = log.Printf` when `-verbose` is set and leave `nil` otherwise | High | S |
| 1.5 | **Telemetry suppression across dev & slim builds:** keep `ts_omit_logtail` in slim builds and suppress `logtail` uploads in non-slim dev builds (default `TS_NO_LOGS_NO_SUPPORT` unless explicitly opted in), verifying no unwanted telemetry upload runs | Low / Privacy | S |
| 1.6 | **Privacy / relay-only mode (`-private`):** opt-in mode that forces DERP-only relaying (`TS_DEBUG_ALWAYS_USE_DERP`), suppresses local LAN endpoints (`TS_DEBUG_OMIT_LOCAL_ADDRS`), disables router UPnP/NAT-PMP/PCP (`TS_DISABLE_PORTMAPPER`), and scrubs `Hostinfo` metadata (`hostinfo.RegisterHostinfoNewHook`: never leak OS hostname, OS build/version, device model, or package info; use a generic default node name when `-hostname` is omitted) so peers cannot see your public IP, LAN IPs, or machine fingerprint | Privacy | M |
| 1.7 | **Exclusive state-dir lockfile (`internal/lock`):** prevent two instances from sharing one state directory and kicking each other off the Tailscale control server, with clean release on exit | Medium | S |
| 1.8 | **Foundation unit tests:** cover mapping parser edge cases (query strings with `=`, invalid specs), loopback guard & warning paths, fail-fast pre-bind checks, verbose/telemetry defaults, `-private` knob/hostinfo scrubbing, and lockfile contention/release | Gate | S |

**Pass 1 acceptance:** Monolith split cleanly into `internal/` packages, CLI fails fast on bad flags/ports before `tsnet` boots, loopback binding, `-private` relay/hostinfo privacy mode, and state-dir locking are enforced by tests, and `go vet`/`go test`/`-Slim` pass.

### Pass 2: Transport/Proxy Hardening, Graceful Teardown & Data-Plane Tests [Completed]

*Depends on: Pass 1.*
*Package ownership:* `internal/forward/`, `internal/proxy/`, `internal/node/`, `cmd/taildock/`.

> **Milestone review gate:** Perform an independent correctness, security, and concurrency review of the combined Phase 1 diff (loopback enforcement, proxy header/cookie handling, connection lifecycle, and teardown) before moving to Phase 2.

| # | Task | Audit Priority | Effort |
|:---|:---|:---:|:---:|
| 2.1 | **Reverse proxy redirects & cookies:** add `ModifyResponse` on `-http` to rewrite same-origin `Location` headers back to the local listen address and strip mismatched `Set-Cookie` `Domain` attributes | High | M |
| 2.2 | **HTTP transport pool & timeouts:** tune `http.Transport` (`MaxIdleConns: 100`, `MaxIdleConnsPerHost: 32`, `IdleConnTimeout: 90s`, `TLSHandshakeTimeout: 10s`, `ExpectContinueTimeout: 1s`) plus a 15s dial timeout on `-http` forwarding to eliminate parallel-request connection churn and hung requests to offline peers | Perf | S |
| 2.3 | **Plain-HTTP proxy hygiene:** strip RFC 9110 hop-by-hop headers (including `Connection`-nominated headers) and handle HTTP `101` upgrade responses cleanly on the non-CONNECT branch of `-proxy` | Medium | S |
| 2.4 | **Graceful shutdown & connection teardown:** track HTTP servers and active `-tcp` / `CONNECT` connections in a wait group, cancel/close them on `SIGINT`/`SIGTERM`, wait for shutdown before exiting, and add exponential backoff on transient `Accept()` errors | Medium / Low | M |
| 2.5 | **Data-plane unit tests:** cover redirect & cookie rewriting, pooled transport timeouts, RFC 9110 hop-by-hop header stripping & HTTP `101` upgrades, HTTP/TCP forwarders, `Accept()` backoff, and clean shutdown connection teardown | Gate | M |

**Phase 1 exit:** Every v0.1 audit finding resolved, `go vet ./...` and `go test ./...` green, slim binary `< 18.0 MB`, and parallel HTTP/WebSocket traffic (such as T3 Code) runs over pooled connections with clean `Ctrl+C` teardown.

---

## Phase 2: Power-User Networking, Profiles & Diagnostics [Completed] (`v0.3`)

*Depends on: Phase 1.*
*Goal:* Deliver a feature-complete zero-admin CLI across Windows, Linux, and macOS by unlocking capabilities already inside `tailscale.com` (SOCKS5+HTTP mux, reverse sharing, exit nodes) alongside `-preserve-host`, saved profiles, cleaner onboarding/log hygiene, and direct-vs-DERP diagnostics.

### Pass 3: Dual SOCKS5+HTTP Proxy Mux, Reverse Sharing, Exit Nodes & Host Preservation [Completed]

*Depends on: Pass 2.*
*Package ownership:* `internal/proxy/`, `internal/forward/`, `internal/node/`, `scripts/build.*` (verify build-tag compatibility).

| # | Task | Effort |
|:---|:---|:---:|
| 3.1 | **Combined SOCKS5 + HTTP proxy on one port:** multiplex `tailscale.com/net/proxymux` + `tailscale.com/net/socks5` on `-proxy` with optional username/password auth (works for browsers, `curl`, and SSH `ProxyCommand`) | M |
| 3.2 | **Reverse sharing (`-expose`):** expose local services onto your tailnet (`-expose [remotePort=]127.0.0.1:localPort`, optional TLS via `srv.ListenTLS`) with zero admin rights; verify slim-build tag compatibility (`ts_omit_acme` / `ts_omit_serve`) and measure binary size delta | M |
| 3.3 | **Exit node support (`-exit-node <peer>`):** route outbound proxy traffic through a tailnet exit node via `LocalClient.EditPrefs`, with clear validation and reset behavior | S |
| 3.4 | **Preserve incoming `Host` option (`-preserve-host`):** opt-in flag on `-http` forwarding that preserves the incoming loopback `Host` header instead of rewriting it to the upstream host, enabling RFC 9449 DPoP-bound apps (such as T3 Code over HTTPS) to work over `-http` as well as `-tcp` | S |
| 3.5 | **Networking tests:** unit & local integration tests for SOCKS5+HTTP multiplexing (with and without auth), reverse `-expose` listener setup, exit-node preference wiring, and `-preserve-host` behavior | M |

**Pass 3 acceptance:** Single `-proxy` port speaks both SOCKS5 and HTTP/CONNECT with optional auth, `-expose` shares local ports onto the tailnet (including verified TLS behavior in `-Slim` builds), `-exit-node` routes outbound traffic cleanly, and `-preserve-host` works with DPoP-style upstreams.

**Verified on Linux, Go 1.27.4.** Vet, unit tests, race detection, slim-tag tests and CGO-disabled amd64 builds for Linux, Windows (PowerShell) and macOS passed. Windows slim measured 18.72 MiB (+1.40 MiB from the 17.32 MiB baseline). A local two-node test exercised both proxy protocols, exit routing, reverse TCP sharing, Host preservation and shutdown. A separate slim-tag `ListenTLS` handshake with a test issuer passed with ACME enabled and Serve omitted. Public certificate issuance was outside the test.

### Pass 4: Saved Profiles, Clean First-Run Login & Peer Diagnostics [Completed]

*Depends on: Pass 3 (so saved profile schemas cover `-http`, `-tcp`, `-proxy` + auth, `-expose`, `-exit-node`, and `-preserve-host` without schema churn).*
*Package ownership:* `internal/config/`, `internal/node/`, `cmd/taildock/`.

| # | Task | Effort |
|:---|:---|:---:|
| 4.1 | **Saved profiles & config file:** store named presets in `%LOCALAPPDATA%\taildock\config.json` (Windows), `$XDG_CONFIG_HOME/taildock/config.json` / `~/.config/taildock/config.json` (Linux), or macOS user config dir supporting `-config`, `-profile <name>`, default profile auto-load, custom `hostname`, `private` mode, `preserve-host`, and explicit CLI flag overrides | M |
| 4.2 | **Cleaner first-run login, `-open` & log hygiene:** deduplicate `tsnet`'s repeated 5-second auth URL spam, print the login URL cleanly once, add `-open` to launch it automatically in the default browser (Windows/Linux/macOS), and suppress harmless non-admin Windows `ipconfig /flushdns` log noise in non-verbose mode | S |
| 4.3 | **Peer & latency diagnostics:** upgrade `-peers` to show direct UDP vs. DERP relay status, shared-from-another-tailnet badge, and OS; add `-ping <host>` using `LocalClient.Ping` | S |
| 4.4 | **Config & diagnostics tests:** unit tests for cross-platform profile loading, validation, and CLI-override merging, auth URL deduplication, log filtering, and `-peers` / `-ping` formatting | S |

**Verified on Linux, Go 1.27.4.** Vet, 212 tests and subtests with none skipped, race detection, slim-tag tests and the three amd64 builds passed. Windows slim measured 18.80 MiB. A local test control server and two nodes exercised profile overrides, authenticated HTTP and SOCKS5, exit routing, reverse forwarding, direct and relay-only ping, and one login message and launcher call across repeated prompts. The launcher was a test double. Windows and macOS runtime behavior and production sign-in remain unverified.

**Phase 2 exit:** Feature-complete zero-admin CLI across Windows, Linux, and macOS supporting outbound HTTP/WS/TCP forwards (`-preserve-host`), combined SOCKS5+HTTP proxy, reverse sharing, exit nodes, saved profiles, clean first-run login & log hygiene, and direct-vs-DERP diagnostics.

---

## Phase 3: Live Control Plane & Embedded Local Dashboard [Completed] (`v0.4`)

*Depends on: Phase 2.*
*Goal:* Add live tunnel management without restarting `tsnet` and ship a lightweight embedded localhost web dashboard (`//go:embed`, zero Electron) while preserving full headless CLI mode across Windows, Linux, and macOS.

### Pass 5: Runtime Tunnel Manager & Hardened Local Control API [Completed]

*Depends on: Pass 4.*
*Package ownership:* `internal/manager/`, `internal/api/`, `internal/config/`.

> **Architecture & security gate:** Before coding, define concurrency invariants for live tunnel mutation and threat-model the localhost API (`Host`/`Origin` validation, per-session token auth, DNS-rebinding & CSRF defenses, bounded event ring buffer).

| # | Task | Effort |
|:---|:---|:---:|
| 5.1 | **Runtime tunnel manager (`internal/manager`):** add, edit, start, stop, inspect status/counters, and persist `-http`, `-tcp`, `-expose`, and `-proxy` rules live without restarting `tsnet`, plus a bounded in-memory log/error ring buffer | M |
| 5.2 | **Hardened localhost control API (`internal/api`):** serve JSON endpoints strictly on `127.0.0.1:<ui-port>` protected by `Host`/`Origin` checks and a per-session token (CSRF and DNS-rebinding resistant) covering node/auth status, peers/ping, exit-node selection, tunnel CRUD, and live logs | M |
| 5.3 | **Manager & API tests:** concurrency tests for live tunnel lifecycle + config persistence, and security tests asserting rejection of invalid `Host`, cross-origin requests, and missing/invalid session tokens | M |

**Execution order.** [ADR-0009](DECISIONS.md#adr-0009-live-sessions-and-the-localhost-control-boundary) defines ownership and failure handling. Implement per-rule lifetimes, counting and explicit profile snapshots first. Mount the authenticated API before login, then check the integrated process against a local control server. Gate the dashboard on security, race, traffic, saved-profile and platform checks.

**Verified on Linux with Go 1.27.4.** Vet and 249 tests and subtests in each of the default, race and slim runs passed with no skipped tests. CGO-disabled amd64 slim builds passed for Windows (PowerShell, 19.07 MiB), Linux and macOS. A local two-node test covered login readiness, authorization, HTTP, TCP, reverse shares, authenticated SOCKS5 and HTTP, counters, ping, exit selection and reset, same-port edits, toggles, deletion, profile saving and headless CLI shutdown. The regression suite covers failed edits, concurrent mutations, event privacy and profile reload. Public login and native Windows and macOS execution remain untested.

**Pass 5 acceptance:** Tunnels and exit-node state can be managed live via a security-hardened localhost JSON API with zero `tsnet` restarts and full concurrency/security test coverage.

### Pass 6: Embedded Localhost Web Dashboard [Completed] *(UI-heavy — design gate first)*

*Depends on: Pass 5.*
*Package ownership:* `internal/ui/` (`//go:embed` static assets), asset mounting in `internal/api/`.

> **Design gate:** Before implementing UI code, prepare reference screens, design tokens, component rules, layout states (onboarding/login, connected dashboard, active tunnels, peer list, error/offline), and responsive rules.

| # | Task | Effort |
|:---|:---|:---:|
| 6.1 | **Dashboard design spec:** define visual tokens, light/dark themes, component states (login, connected overview, active tunnels, peer browser with direct/DERP latency, exit-node selector, live log panel, error/offline banners), and narrow/desktop responsive rules | S |
| 6.2 | **Lightweight embedded web UI (`//go:embed`, zero Electron/external runtime):** implement the localhost dashboard wired to the Pass 5 control API (login flow, peer browser with live direct/DERP latency & ping, one-click tunnel creation/edit/toggle, exit-node selector, live traffic/error log) | L |
| 6.3 | **Visual QA & CLI regression check:** verify light/dark themes and narrow/desktop viewports in a real browser, confirm zero regressions to headless CLI mode, and record the slim binary size delta | M |

**Verified on Linux with Go 1.27.4.** Browser checks covered light and dark at 1440 × 900 and 390 × 844, plus overflow and dialog checks at 320 px. Tested sign-in and connected states, real traffic and counters, peer ping, tunnel creation from a peer, edits, toggles, deletion, exit selection and reset, saving, log filters and pause, conflict feedback, keyboard dismissal, empty and disconnected states. The final browser check had no console errors.

Vet, JavaScript syntax, 254 tests and subtests in both standard and slim runs, and the three CGO-disabled amd64 slim builds passed. Windows slim measured 20,047,360 bytes (19.12 MiB). One race run timed out saving a profile during high host I/O pressure. Two independent save tests stalled concurrently. An isolated `CGO_ENABLED=1 go test -race -p 1 ./...` run passed all 254 with the original assertions and timeout. No tests were skipped. A local test control server and two nodes exercised the slim binary with and without the dashboard. Native Windows and macOS runtime behavior, public sign-in and public certificate issuance remain unverified.

**Phase 3 exit:** Single portable binary serves a polished, security-hardened localhost dashboard for managing login, peers, exit nodes, and tunnels visually while preserving full headless CLI operation.

---

## Phase 4: Desktop Companion (Windows & Linux) & Optional Per-User PAC [Verified locally] (`v0.5`)

*Depends on: Phase 3.*
*Goal:* Deliver a zero-admin desktop companion on Windows and Linux (native tray / headless lifecycle, user-scope autostart, single-instance handoff) plus optional crash-safe per-user PAC auto-routing so browsers and Electron apps (including T3 Code) can resolve `*.ts.net` and `100.64.0.0/10` directly without manual port forwarding.

### Pass 7: Native System Tray & Zero-Admin Autostart (Windows & Linux) [Completed]

*Depends on: Pass 6.*
*Package ownership:* `internal/tray/` (Windows build-tagged + Linux StatusNotifier/headless support + macOS stub), `internal/lifecycle/`, `cmd/taildock/`.

| # | Task | Effort |
|:---|:---|:---:|
| 7.1 | **Windows & Linux tray / desktop companion:** zero-CGo Windows system tray icon (status indicator, open dashboard, quick toggle saved tunnels/proxy, quit) plus Linux desktop parity (clean headless/dashboard-launcher mode and optional zero-root StatusNotifier/tray integration, with `-no-tray` always available) | M |
| 7.2 | **Zero-admin user autostart & single-instance handoff:** optional `shell:startup` shortcut toggle on Windows, optional `systemd --user` service unit / XDG `~/.config/autostart/taildock.desktop` helper on Linux (zero root), and cross-platform single-instance handoff so a second launch opens/focuses the running dashboard instead of failing on the state lockfile | M |
| 7.3 | **Automatic profile activation:** let users choose a saved profile to connect at sign-in without opening the dashboard. Make this opt-in. If the selected profile is missing or invalid, show an error and leave tunnels off instead of loading another profile. | S |
| 7.4 | **Network recovery:** handle offline sign-in and network interruptions. When connectivity returns, automatically restore service for enabled tunnels with backoff on transient failures. Respect manual stops and show when sign-in is required. | M |
| 7.5 | **Lifecycle & cross-compile tests:** cover single-instance handoff, Windows/Linux autostart, profile selection, offline startup and network loss/recovery, plus `CGO_ENABLED=0` cross-compile checks for Windows, Linux, and macOS | S |

**Pass 7 acceptance:** Double-clicking `taildock.exe` runs cleanly in the Windows system tray, Linux users get zero-root `systemd --user` / XDG autostart and desktop/headless parity, single-instance handoff focuses the dashboard cleanly, `-no-tray` preserves headless mode, and Windows/Linux/macOS builds stay green.

On Windows and Linux, enable a saved profile for sign-in and start offline. Bring the network up and verify a new connection through the selected tunnel succeeds without opening the dashboard. Stop one tunnel, interrupt the network, then reconnect. Verify the remaining tunnels accept new connections without duplicate listeners and the stopped tunnel stays off.

**Verified on Linux with Go 1.27.4.** All 292 tests and subtests passed in each of the default, race and slim runs with no skips. Linux and Windows vet, JavaScript syntax, a private D-Bus watcher test under race detection and CGO-disabled amd64 slim builds passed. PowerShell built Windows at 20,182,528 bytes (19.25 MiB), Linux measured 25,895,072 bytes and macOS 19,869,072 bytes. Two local nodes tested a delayed control connection at sign-in, both selected forwards, owner handoff via a test launcher, service loss, reconnection, manual stop and shutdown. Settings tests used private files and mocked OS commands. Native Windows execution, graphical tray rendering, live login services and physical network changes still need desktop validation.

### Pass 8: Crash-Safe Per-User PAC Auto-Routing [Verified locally]

*Depends on: Pass 7 (tray/dashboard toggle and clean shutdown hooks).*
*Package ownership:* `internal/pac/`, wiring in `internal/api/`, `internal/tray/`, and `cmd/taildock/`.

> **Safety & architecture gate:** Must uphold Non-Negotiable Invariant #5 — strictly opt-in, per-user only (Windows `HKCU` / Linux per-user desktop settings, zero admin/root), mandatory backup/restore on exit and logoff/shutdown, stale-entry recovery on next startup, and clean policy-lockout detection. Independent pre-PR safety review required.

| # | Task | Effort |
|:---|:---|:---:|
| 8.1 | **Local PAC endpoint & script generator:** serve `http://127.0.0.1:<port>/proxy.pac` routing `*.ts.net` and `100.64.0.0/10` through `taildock`'s local proxy while keeping all other traffic `DIRECT` | M |
| 8.2 | **Opt-in per-user PAC registration & crash-safe backup/restore (Windows & Linux):** register `AutoConfigURL` under Windows `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings` (with backup, graceful/`WM_ENDSESSION` restore, stale-entry startup recovery, and GPO lockout detection) plus optional Linux per-user GNOME `gsettings` / KDE proxy auto-config & shell `HTTP_PROXY`/`NO_PROXY` helper with matching backup/restore semantics | M |
| 8.3 | **PAC & state-machine tests:** unit tests for PAC script generation/matching and the backup/restore state machine (fresh enable, disable, crash + stale startup recovery, existing user PAC preservation, GPO/policy read-only lockout), plus cross-platform slim build verification | S |

**Verified on Linux with Go 1.27.4.** All 389 tests and subtests passed in each of the default, race and slim runs with no skips. Vet passed for Linux, Windows and macOS. JavaScript syntax, dashboard state transitions in a simulated DOM and the isolated D-Bus watcher under race detection passed. CGO-disabled amd64 slim builds measured 20,268,032 bytes for Windows (19.33 MiB, PowerShell), 26,009,760 bytes for Linux and 19,889,920 bytes for macOS.

The Linux binary served the PAC script during a two-node test. Node.js checked 533 routing cases and fetched an HTTP response from the peer through the proxy selected by the script. Isolated settings tests covered policy lockout, competing processes, a successful command that saved nothing, partial application, failed rollback, retry, clean exit and recovery after a forced stop. Tests used a simulated GNOME settings tool, temporary KDE files on a private bus and a mock Windows registry. No personal settings were changed.

**Independent safety review.** A failed systemd profile change now restores and reloads the prior unit. An isolated CLI check verified that a failed switch leaves the original sign-in profile on disk. When GNOME policy masks a user PAC URL, recovery now retains the backup until the keys become writable again. A request to enable routing during a failed restore returns a conflict and preserves the pending recovery. KDE registration refuses unsupported proxy group modifiers before writing. The Linux tray and proxy adapters now share session bus discovery, including the runtime socket used by systemd user services.

**Open checks.** Before release, use disposable desktop accounts to check Explorer startup, tray rendering, sign-in services, physical network loss and recovery, Windows registry and WinINet behavior at logoff, GNOME and KDE notifications, and routing in a real browser or Electron app. macOS was cross-built only.

**Phase 4 exit:** Portable zero-admin Windows & Linux desktop companion where browsers and Electron apps (including T3 Code) can optionally resolve `*.ts.net` and `100.64.0.0/10` directly without manual port forwarding, with verified clean proxy restoration on exit or crash.

---

## Phase 5: Cross-Platform CI, Releases & User Documentation [Verified locally] (`v1.0`)

*Depends on: Phase 4 (task `9.1` may optionally be pulled forward anytime after Pass 1).*
*Goal:* Ship a public-ready open-source `v1.0` with automated CI, reproducible multi-platform GitHub Releases, and complete user documentation.

### Pass 9: CI, Tag-Driven GitHub Releases & Documentation [Verified locally]

*Package ownership:* `.github/workflows/`, `scripts/`, `README.md`, `docs/`.

| # | Task | Effort |
|:---|:---|:---:|
| 9.1 | **GitHub Actions CI workflow:** run `go vet ./...`, `go test ./...` (with `-race` on Linux/macOS), slim cross-builds for Windows/Linux/macOS `amd64` + `arm64`, and automated slim binary size reporting (soft bloat warning, not a hard ceiling) | S |
| 9.2 | **Tag-driven GitHub Releases workflow:** attach portable binaries, SHA-256 checksums, and build version metadata (`-ldflags -X` + `-version` flag) | S |
| 9.3 | **Complete user documentation:** Windows & Linux quickstarts, T3 Code / SSH / browser setup guides, corporate/SmartScreen FAQ, PAC & privacy notes, and troubleshooting | S |

**Local verification with Go 1.27.4.** All 390 tests and subtests passed in the standard, race and slim runs, with no skips. Vet passed for Linux, Windows and macOS. The PowerShell slim build, Bash slim build, private D-Bus tray test, dashboard syntax check and actionlint passed. The [quickstart](QUICKSTART.md) checksum commands accepted the downloads and rejected corrupted copies in PowerShell and Bash on Linux.

Two builds of the same commit produced six byte-identical binaries and matching SHA-256 manifests. The Linux amd64 binary reported the expected version, commit, target and Go version. The packaging script rejected malformed versions, dirty versioned builds and existing output directories. A simulated size increase produced a warning without blocking packaging.

| Portable binary | amd64 bytes | arm64 bytes |
|---|---:|---:|
| Windows | 20,269,056 | 18,521,600 |
| Linux | 26,009,760 | 24,182,944 |
| macOS | 19,894,032 | 18,551,058 |

**Release checks.** A local stand-in for the GitHub CLI confirmed that the publish step selected six binaries and SHA256SUMS. A moved tag, a modified binary and a missing checksum each blocked publication. Independent QA found no blockers or major issues. The publish check now looks up the tag explicitly, even if a branch has the same name. The Linux quickstart matches the exact filename so an extra signature file cannot affect verification. Both cases passed local regression checks. No release or tag was created. Run the hosted jobs and finish the Phase 4 native desktop checks before publishing.

**Phase 5 exit:** Public-ready open-source release with automated CI, reproducible cross-platform binaries, verified checksums, and clear user documentation.
