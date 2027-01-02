# <img src="assets/logo.svg" width="32" alt=""> taildock

taildock is a portable, userspace Tailscale client for Windows, macOS, and Linux. Built on [tsnet](https://pkg.go.dev/tailscale.com/tsnet), it runs as a single executable without administrator rights, a network driver, or a background service.

taildock joins your tailnet as its own device. You choose which apps use it through local port forwards or a proxy. Your system routes and DNS settings stay unchanged.

[Windows and Linux quickstart](docs/QUICKSTART.md) covers downloads, checksum verification, browser access, SSH and T3 Code. You can also [build from source](#build-and-run).

## What it does

- **Web and TCP forwarding.** Map a local port to an HTTP or WebSocket app (`-http`) or a TCP service such as SSH or RDP (`-tcp`).
- **Local proxy and exit nodes.** Serve SOCKS5 and HTTP, including HTTPS via CONNECT, on one port (`-proxy`), with optional authentication and exit node routing (`-exit-node`).
- **Share local services.** Let authorized peers reach a local service over TCP (`-expose`) or TLS (`-expose-tls`).
- **Embedded dashboard.** Use `-ui` to manage live tunnels, search and ping peers, switch exit nodes, and inspect traffic.
- **Profiles and diagnostics.** Load a saved JSON profile (`-profile`), list peers (`-peers`), or check latency and see whether a connection is direct or relayed (`-ping`).
- **Relay-only mode.** Use `-private` to route peer traffic through DERP relays, omit local network addresses, and reduce the device information shared with peers.

## Build and run

You'll need [Go 1.27.4 or newer](https://go.dev/dl/) to build. Run the commands for your platform from the repository root.

**Windows (PowerShell)**

```powershell
.\scripts\build.ps1 -Slim
.\dist\taildock.exe -ui
```

**macOS and Linux**

```sh
bash scripts/build.sh --slim
./dist/taildock -ui
```

Open the full dashboard link printed in the terminal and sign in to Tailscale if prompted. **Keep the link private.** The part after `#` grants control of the session. Press `Ctrl+C` in the terminal to disconnect.

To install the executable in `$HOME/.local/bin` instead of `dist/`, add `-Install` on Windows or `--install` on macOS and Linux to the build command.

Double-click the Windows executable or use `-desktop` for the [tray and optional sign-in startup](docs/USAGE.md#use-the-desktop-companion). [Automatic browser routing](docs/USAGE.md#automatic-browser-routing) is off by default.

## Examples

Run one command at a time. Replace `workstation` with your peer's name or Tailscale IP. If `taildock` isn't on your PATH, use `.\dist\taildock.exe` on Windows or `./dist/taildock` on macOS and Linux.

```sh
# Open the web app at http://127.0.0.1:8080 and use SSH on 127.0.0.1:2222
taildock -http 8080=http://workstation:3000 -tcp 2222=workstation:22

# Start an HTTP and SOCKS5 proxy on 127.0.0.1:1055
taildock -proxy 1055

# Share a local web app over HTTPS (requires MagicDNS and HTTPS certificates)
taildock -hostname preview -expose-tls 443=3000

# List peers or check the connection to one of them
taildock -peers
taildock -ping workstation
```

## Defaults and limitations

- **Local access.** Forwards and proxies listen on `127.0.0.1` by default. The dashboard always stays on that address and requires a session token to access its API.
- **Proxy behavior.** In a terminal with no flags and no default profile, taildock starts the proxy on port 1055. Running `-ui` or `-desktop` alone skips this default. SOCKS5 supports TCP only.
- **Log uploads.** Slim builds omit `logtail`. Standard builds disable log uploads by default.
- **Network access.** taildock creates no system-wide network interface. Use `taildock -ping workstation` to test a peer through taildock.
- **One process per state directory.** Combine multiple tunnels in one command or manage them from the dashboard.

## Documentation

- [Usage guide](docs/USAGE.md) — command-line examples, dashboard, profiles, privacy, and troubleshooting
- [Design decisions](docs/DECISIONS.md) — architecture, security, and trade-offs
- [Roadmap](docs/ROADMAP.md) — completed work and planned features
- [Release process](docs/RELEASING.md) - local builds, CI checks and release tags

## License

taildock is available under the [MIT License](LICENSE). It is an independent, unofficial project built on tsnet and is not affiliated with Tailscale Inc.
