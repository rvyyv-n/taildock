# taildock

**Portable, zero-admin userspace client for Tailscale.**

`taildock` embeds a real Tailscale node (WireGuard, NAT traversal, DERP relay fallback, MagicDNS) inside a single standalone executable using Tailscale's open-source [`tsnet`](https://pkg.go.dev/tailscale.com/tsnet) library—no Windows installer, no virtual network driver, no system service, and no administrator / UAC elevation required.

Built for locked-down work, school, and shared laptops where installing the standard Tailscale client isn't possible.

> **Disclaimer:** `taildock` is an independent, unofficial open-source project built on Tailscale's open-source `tsnet` Go library. It is not affiliated with, sponsored by, or endorsed by Tailscale Inc. "Tailscale" is a registered trademark of Tailscale Inc.

## Status

Currently at **v0.1 baseline** (CLI userspace HTTP/WebSocket reverse proxy, raw TCP forwarder, and HTTP/CONNECT proxy). See [docs/ROADMAP.md](docs/ROADMAP.md) for the planned build passes—including core hardening, combined SOCKS5+HTTP proxying, saved profiles, an embedded local dashboard, a zero-CGo Windows system tray, and optional per-user PAC routing for `*.ts.net` and `100.64.0.0/10`.

## Quick Start

### Build & install (Windows PowerShell)

```powershell
# Slim ~17 MB build (stripped, omits unused Tailscale subsystems and logtail telemetry)
.\scripts\build.ps1 -Slim -Install
```

Or build without installing:

```powershell
.\scripts\build.ps1 -Slim
```

On macOS / Linux:

```bash
./scripts/build.sh --slim --install
```

### Usage

```powershell
# 1. Authenticate once and list reachable tailnet peers
taildock -peers

# 2. Reverse-proxy a tailnet web/WebSocket app (HTTP or HTTPS) to localhost
taildock -http 3774=http://friends-pc:3773
taildock -http 3774=https://friends-pc.tailxxxx.ts.net

# 3. Forward raw TCP (SSH, RDP, databases)
taildock -tcp 2222=100.x.y.z:22

# 4. Run a local HTTP/HTTPS proxy onto your tailnet
taildock -proxy 127.0.0.1:1055
```

Login state persists in `%LOCALAPPDATA%\taildock` on Windows (or your OS user config directory elsewhere). Remove the binary and that folder to uninstall cleanly—nothing is written to the registry, drivers, or system directories.

## What Works Without Admin vs. Full Tailscale

| Capability | taildock | Official Tailscale app |
|---|---|---|
| Requires admin / UAC / root | No | Yes |
| Encrypted WireGuard + direct UDP + DERP | Yes | Yes |
| MagicDNS resolution for targets & proxy | Yes | Yes (system-wide) |
| Local HTTP/WebSocket & TCP port forwarding | Yes | Direct routing |
| System-wide virtual NIC (`100.x.y.z` everywhere) | No | Yes |
| Browser auto-routing for `*.ts.net` (per-user PAC) | Planned (Pass 4) | Built-in |
| System tray + embedded localhost dashboard | Planned (Passes 3–4) | Built-in |

## Project Layout

- `cmd/taildock/`: CLI entry point
- `scripts/`: cross-platform standard and slim (`ts_omit_*`) build scripts
- `docs/ROADMAP.md`: numbered build passes and verification gates
- `docs/DECISIONS.md`: architecture decision records (ADRs)
- `AGENTS.md`: repository working brief and invariants

## License

MIT — see [LICENSE](LICENSE).
