# AGENTS.md

Tracked repository brief for **taildock** (`github.com/rvyyv-n/taildock`), a portable, zero-admin userspace client for Tailscale built in Go on top of `tailscale.com/tsnet`.

## Layout

- `cmd/taildock/`: thin CLI entrypoint wiring flags, state locking, pre-bind validation, `tsnet`, and graceful shutdown.
- `internal/config/`: CLI flags, strict JSON profiles and overrides, mapping parser, loopback normalization, duplicate/wildcard conflict checks, and fail-fast listener pre-binding.
- `internal/manager/` owns live rules, cancellation, counters, event history and explicit profile snapshots.
- `internal/api/` serves the opt-in loopback control API and protects dashboard requests. See [ADR-0009](docs/DECISIONS.md#adr-0009-live-sessions-and-the-localhost-control-boundary).
- `internal/ui/` embeds the dashboard assets directly.
- `internal/tray/` owns the native Windows message pump, Linux StatusNotifier menus and the Windows session shutdown hook.
- `internal/lifecycle/` owns per-user sign-in entries, authenticated dashboard handoff and cancellable desktop startup retries.
- `internal/pac/` owns the loopback routing script, per-user settings lock, durable recovery journal and OS adapters. Test only with isolated user directories and simulated settings.
- `internal/lock/`: cross-platform exclusive state-dir lockfile (`LockFileEx` on Windows, `Flock` on Unix).
- `internal/node/`: `tsnet.Server` setup, `Dialer` interface, telemetry defaults, opt-in `-private` relay-only mode (`envknob` + `hostinfo` scrubbing), pooled HTTP/1.1 transport, exit-node preferences, share listeners, login handling and peer diagnostics.
- `internal/forward/`: HTTP/WebSocket reverse proxy (Host/Origin hardening, redirect/cookie rewriting), TCP forwarding in both directions, TLS termination, `Accept()` backoff, and connection tracking/teardown.
- `internal/proxy/`: Combined SOCKS5 (TCP) and HTTP/HTTPS `CONNECT` proxy with optional shared authentication, hop-by-hop header stripping, streaming flush, trailers, HTTP `101` upgrades, and self-loop/loopback target protection.
- `scripts/build.ps1`, `scripts/build.sh`: reproducible standard and slim (`ts_omit_*`, `-s -w`) builds and optional user-scope install.
- `scripts/slim-tags.txt` lists the build tags shared by both local builders and the six portable binaries built by `scripts/release.sh`.
- `.github/workflows/ci.yml` tests all three platforms. Only tag pushes can publish. See [the release guide](docs/RELEASING.md) for local rehearsals and release checks.
- `docs/ROADMAP.md`: logical phases (Phases 0–5), numbered build passes (Passes 0–9), acceptance criteria, and verification gates.
- `docs/DECISIONS.md`: architectural decision records (ADRs).
- `t3.json`: workspace scripts for T3 Code.

## Commands & Verify

```powershell
go vet ./...                          # static analysis
go test ./...                         # run unit tests
.\scripts\build.ps1                   # dev build to dist\taildock.exe
.\scripts\build.ps1 -Slim             # release/slim build (~19 MB, no logtail)
.\scripts\build.ps1 -Slim -Install    # slim build + install to $HOME\.local\bin\taildock.exe
```

On Linux, run `bash scripts/release.sh` to build and checksum all six targets locally in `dist/dev`. This leaves Git tags and GitHub Releases untouched.

## Non-Negotiable Invariants

1. **Zero admin / zero system footprint:** `taildock` must run entirely as an unprivileged standard user on Windows, macOS, and Linux. Never require UAC elevation, Wintun drivers, Windows services, or HKLM/Program Files writes.
2. **Loopback by default:** Local proxy, forwarder, and dashboard listeners must bind `127.0.0.1` by default (including shorthand `:port`). Binding non-loopback interfaces must require an explicit address and emit a clear warning.
3. **No surprise telemetry:** Slim/release builds omit `logtail` (`ts_omit_logtail`) so operational logs are not uploaded to external logging endpoints by default.
4. **Single-binary, low-dependency discipline:** Prefer the Go standard library and packages already pulled by `tailscale.com` (e.g. `net/socks5`, `net/proxymux`, `//go:embed`) before adding external dependencies. Keep CGO disabled (`CGO_ENABLED=0`) for clean portable Windows builds.
5. **Safe per-user PAC teardown (Phase 4 / Pass 8+):** Any optional HKCU proxy/PAC feature must back up the prior user setting, restore it cleanly on exit, and recover stale `taildock` entries on next startup.
6. **Trademark clarity:** Keep `taildock` clearly labeled as an independent, unofficial project built on `tsnet`, not affiliated with Tailscale Inc.

## Development Workflow

- Follow `docs/ROADMAP.md` pass by pass and record architectural trade-offs in `docs/DECISIONS.md`.
- Every pass must clear `go vet ./...`, `go test ./...`, and `.\scripts\build.ps1 -Slim` before being marked complete.
- Never commit compiled binaries (`*.exe`, `dist/`), state directories, or local logs.
