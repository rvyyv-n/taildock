<div align="center">

<p>
  <picture>
    <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg" />
    <img src="assets/logo.svg" width="88" height="88" alt="taildock logo" />
  </picture>
</p>

<h1>taildock</h1>

<p>
  <strong>Portable, zero-admin userspace client for Tailscale.</strong><br />
  Reach tailnet web apps, SSH, and internal services from locked-down machines—no installer, no drivers, no UAC prompt.
</p>

<p>
  <img src="https://img.shields.io/badge/platform-Windows%20%C2%B7%20macOS%20%C2%B7%20Linux-161b22?style=flat-square" alt="Platform: Windows, macOS, Linux" />
  <img src="https://img.shields.io/badge/engine-Go%20%2B%20tsnet-00add8?style=flat-square" alt="Go + tsnet" />
  <img src="https://img.shields.io/badge/privileges-zero%20admin-2ea043?style=flat-square" alt="Zero admin required" />
  <img src="https://img.shields.io/badge/slim%20binary-~19%20MB-5b6cff?style=flat-square" alt="Slim binary ~19 MB" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-6e7681?style=flat-square" alt="MIT License" /></a>
</p>

<p>
  <a href="#quick-start"><b>Quick Start</b></a> &nbsp;&middot;&nbsp;
  <a href="#highlights">Highlights</a> &nbsp;&middot;&nbsp;
  <a href="#usage">Usage</a> &nbsp;&middot;&nbsp;
  <a href="#comparison">Comparison</a> &nbsp;&middot;&nbsp;
  <a href="#roadmap">Roadmap</a> &nbsp;&middot;&nbsp;
  <a href="docs/DECISIONS.md">Decisions</a>
</p>

</div>

---

## Why taildock

The official Tailscale Windows client requires administrator privileges to install its Wintun virtual network driver and background service. On work, school, or shared laptops where UAC elevation isn't available—and WSL isn't installed—you're locked out of your own tailnet.

**taildock** embeds Tailscale's open-source [`tsnet`](https://pkg.go.dev/tailscale.com/tsnet) userspace networking stack (WireGuard encryption, NAT traversal, DERP relay fallback, and MagicDNS) inside a single portable Go executable. Run it as a standard user to bridge tailnet web apps, WebSockets, SSH, RDP, and proxies onto `localhost`—with zero system footprint.

> [!NOTE]
> **v0.4** adds a local dashboard. Run `taildock -ui` to manage tunnels, check peer latency and select an exit node without restarting the node. See the [roadmap](docs/ROADMAP.md) for planned desktop features.

## Highlights

<table>
  <tr>
    <td width="33%" valign="top">
      <strong>Zero admin, zero footprint</strong><br />
      No MSI installer, no Wintun driver, no Windows service, and no registry edits. Delete the binary and state folder to remove it completely.
    </td>
    <td width="33%" valign="top">
      <strong>Real Tailscale transport + privacy mode</strong><br />
      Full WireGuard end-to-end encryption, direct UDP hole-punching, DERP relay fallback, MagicDNS, and opt-in <code>-private</code> relay-only mode to hide public/LAN IPs and host metadata from peers.
    </td>
    <td width="33%" valign="top">
      <strong>Web &amp; WebSocket ready</strong><br />
      Reverse-proxy HTTP or Tailscale HTTPS apps (including streaming responses and WebSockets) to a hardened <code>127.0.0.1</code> port with redirect/cookie rewriting and DNS-rebinding/CSWSH protection.
    </td>
  </tr>
  <tr>
    <td width="33%" valign="top">
      <strong>Raw TCP forwarding</strong><br />
      Tunnel SSH, RDP, databases, or any TCP service from a tailnet IP or MagicDNS name to localhost in one flag with graceful shutdown teardown.
    </td>
    <td width="33%" valign="top">
      <strong>Built-in tailnet proxy</strong><br />
      Use HTTP, HTTPS CONNECT, or SOCKS5 on one local port. Configure your browser or CLI tool individually and optionally require a username and password.
    </td>
    <td width="33%" valign="top">
      <strong>Slim &amp; telemetry-free builds</strong><br />
      Modular <code>ts_omit_*</code> builds trim the single binary from 31.5 MB down to ~19 MB and strip background <code>logtail</code> uploads.
    </td>
  </tr>
</table>

---

## Quick Start

### Build from source

Requires **Go 1.27+**.

**Windows (PowerShell):**
```powershell
git clone https://github.com/rvyyv-n/taildock.git
cd taildock
.\scripts\build.ps1 -Slim -Install
```

**macOS & Linux:**
```bash
git clone https://github.com/rvyyv-n/taildock.git
cd taildock
bash scripts/build.sh --slim --install
```

The `-Slim` / `--slim` build compiles a stripped `CGO_ENABLED=0` binary (~19 MB on Windows `amd64`) into `$HOME/.local/bin` with unused Tailscale subsystems and `logtail` telemetry omitted. Omit `-Install` / `--install` to output into `dist/` instead.

---

## Usage

### 1. Authenticate once and list reachable peers

```powershell
taildock -peers
taildock -ping workstation
```

On first run, `taildock` prints a Tailscale login URL. Use `-open` to launch your browser automatically, or follow the printed link to add this userspace node to your tailnet (your login state persists in `%LOCALAPPDATA%\taildock` on Windows, or your OS user config directory elsewhere).

`-peers` reports a snapshot. An idle peer has no active path to show. `-ping` probes the peer and reports latency over direct UDP, a DERP relay, or a peer relay. A relayed first reply may switch to direct as the connection warms up.

### 2. Forward a tailnet web / WebSocket app to localhost

```powershell
# Plain HTTP tailnet service
taildock -http 3774=http://friends-pc:3773

# Tailscale HTTPS service (terminates TLS upstream, serves locally on localhost)
taildock -http 3774=https://friends-pc.tailxxxx.ts.net
```

Then open `http://127.0.0.1:3774` in your browser or client app.

If the app checks the local host and port in a signed request (for example, DPoP), add `-preserve-host`. The upstream connection still uses the target URL for dialing and TLS. The app must also agree with the client about the URL scheme and path. Origin rewriting remains a separate setting.

### 3. Forward raw TCP services (SSH, RDP, databases)

```powershell
taildock -tcp 2222=100.x.y.z:22
taildock -tcp 3390=workstation.tailxxxx.ts.net:3389
```

### 4. Use one proxy for HTTP, HTTPS CONNECT and SOCKS5

```powershell
taildock -proxy 127.0.0.1:1055
```

In a second terminal, either command reaches the same tailnet service. The `socks5h` scheme sends the hostname to taildock for resolution.

```sh
curl --proxy http://127.0.0.1:1055 http://workstation:8080/
curl --proxy socks5h://127.0.0.1:1055 http://workstation:8080/
```

Use both `-proxy-user` and `-proxy-pass` to require the same credentials for all three protocols. Command-line passwords may be visible in shell history and process listings. SOCKS5 supports TCP connections only.

Keep the proxy on loopback. HTTP Basic and SOCKS5 password authentication send credentials without encryption between the client and the proxy.

### 5. Optional privacy / relay-only mode (`-private`)

When connecting to shared or third-party tailnet peers and you do not want peers to observe your public IP, local LAN IPs, real computer name, or machine fingerprint:

```powershell
# Forces DERP-only relaying, omits LAN endpoints, disables UPnP/NAT-PMP,
# scrubs host metadata, and defaults the node name to "taildock"
taildock -private -http 3774=https://shared-app.tailxxxx.ts.net

# Override the generic node name explicitly if desired
taildock -private -hostname my-bridge -peers
```

### 6. Share a local service with your tailnet

```sh
taildock -expose 8080=127.0.0.1:3000
taildock -expose-tls 443=3000
```

Run one command at a time. The first forwards tailnet TCP port 8080 to local port 3000. The second terminates TLS on the node's HTTPS name and forwards plaintext to the same service. TLS requires MagicDNS and HTTPS certificates on your tailnet. Omitting the remote port uses the service port.

Only share services you intend other authorized peers to reach. The service sees a local connection, so check its authentication and tailnet access rules first.

### 7. Choose an exit node

```sh
taildock -exit-node home-exit -proxy 1055
```

Use an approved exit peer's name or Tailscale IP. The selection applies to taildock's outbound connections outside the tailnet. It leaves system routes alone. Running listeners without an exit node clears the previous selection. Use `-exit-node=` to explicitly clear it.

### 8. Save a profile

Create a JSON file in your user configuration directory.

| Platform | Default file |
|---|---|
| Windows | `%LOCALAPPDATA%\taildock\config.json` |
| Linux | `$XDG_CONFIG_HOME/taildock/config.json` or `~/.config/taildock/config.json` |
| macOS | `~/Library/Application Support/taildock/config.json` |

```json
{
  "default": "work",
  "profiles": {
    "work": {
      "hostname": "work-bridge",
      "private": true,
      "http": ["3774=https://workstation.example.ts.net"],
      "preserve-host": true,
      "tcp": ["2222=workstation:22"]
    },
    "home": {
      "proxy": "1055",
      "exit-node": "home-exit"
    }
  }
}
```

Run `taildock` to load `work`, or `taildock -profile home` for the proxy. Use `-config` to select a different file. Explicit CLI flags override the profile, including `-private=false`. Repeated flags such as `-http` replace the entire corresponding list.

Profile keys use the same spelling as the flags, without the leading dash. Use arrays for `http`, `tcp`, `expose` and `expose-tls`. Use `-config=` to ignore the file for a single run. Profiles share the same login unless you set separate `state-dir` values.

`-peers` and `-ping` use the profile's node settings without starting its saved listeners or shares. To keep a listener running alongside diagnostics, specify it on the command line. An explicit proxy keeps the profile's credentials and exit route.

Only load files you trust. A profile can share local services with your tailnet. If you store `proxy-user` and `proxy-pass`, the credentials are plaintext. Restrict file access to your account.

### 9. Manage tunnels while the node is running

```sh
taildock -ui
taildock -ui -profile work -ui-port 0
```

Run one command at a time. The first starts the local control server on `127.0.0.1:8282`. The second loads a saved profile and lets the operating system choose an available port. Both honor explicit listener flags and skip the implicit proxy on port 1055. Without `-ui`, the CLI keeps its usual behavior and opens no control port.

Open the exact dashboard link printed by taildock. Use **Sign in to Tailscale** if prompted. Keep the terminal running. Use **Tunnels** to add, edit, start or stop a forward, share or proxy. Open a tunnel’s editor to delete it. **Peers** shows connection paths and offers a ping and a shortcut to a new tunnel. **Activity** keeps the latest 256 events in memory. Pausing the view leaves traffic running.

Treat the complete URL printed in the terminal as a password. The part after `#` contains the session token and changes each time you launch taildock. Anyone with the token and access to the local port can change tunnels and share services. The dashboard removes the fragment from the address bar and holds the token in memory. After a refresh, reopen the full terminal link. Use the printed IPv4 address exactly. A `localhost` alias fails the Host check. Press Ctrl+C to end the session.

Changes take effect immediately. Saving a profile writes the running rules and exit selection, including any proxy credentials in plaintext. Stopped rules stay in memory until you quit. The default profile selection stays unchanged. Use `-profile <name>` to load a newly saved profile. Because HTTP settings are shared within a profile, saving requires matching Preserve Host and Rewrite Origin settings across running HTTP tunnels. Use `-config=` to disable profile access for this run.

<details>
<summary>All CLI flags &amp; clean uninstall</summary>

| Flag | Default | Description |
|---|---|---|
| `-hostname` | `<host>-taildock` *(or `taildock` with `-private`)* | Node name shown in your Tailscale admin console |
| `-state-dir` | `%LOCALAPPDATA%\taildock` | Directory for persisted Tailscale node keys and state (protected by an exclusive lockfile) |
| `-http` | *(none)* | Repeatable HTTP/HTTPS + WebSocket reverse proxy (`[localPort=]http(s)://host[:port]`) |
| `-tcp` | *(none)* | Repeatable raw TCP forward (`localPort=host:port`) |
| `-proxy` | `127.0.0.1:1055` *(when no other mode is set)* | Local HTTP, CONNECT and SOCKS5 proxy address |
| `-proxy-user`, `-proxy-pass` | *(none)* | Require a username and password on both proxy protocols |
| `-expose`, `-expose-tls` | *(none)* | Repeatable tailnet share (`[remotePort=]host:port` or a local port) |
| `-exit-node` | *(none)* | Route outbound connections through an approved exit peer |
| `-preserve-host` | `false` | Keep the incoming Host header on HTTP forwards |
| `-config` | User config file | Select a JSON profile file |
| `-profile` | Configured default | Select a named preset |
| `-ui` | `false` | Enable live control on IPv4 loopback |
| `-ui-port` | `8282` | Port for `-ui`. Use `0` to choose an available port |
| `-open` | `false` | Open the sign-in link in your browser |
| `-peers` | `false` | Show peer OS, sharing and connection status |
| `-ping` | *(none)* | Check peer latency and connection path by name or IP |
| `-rewrite-origin` | `true` | Rewrite local same-origin `Origin` header on `-http` forwards to match upstream |
| `-private` | `false` | Opt-in privacy / relay-only mode (DERP-only, omit LAN IPs, disable portmapper, scrub host metadata) |
| `-verbose` | `false` | Enable backend debug logs |

**Uninstall cleanly:**
```powershell
Remove-Item "$HOME\.local\bin\taildock.exe"
Remove-Item "$env:LOCALAPPDATA\taildock" -Recurse -Force
```

</details>

---

## Comparison

| Capability | taildock | Official Tailscale app |
|---|---|---|
| Requires admin / UAC / root | **No** | Yes (driver + system service) |
| Encrypted WireGuard, direct UDP & DERP relays | Yes | Yes |
| MagicDNS resolution | Yes (for forwards & proxy) | Yes (system-wide) |
| Local HTTP/WebSocket & TCP port forwarding | Yes | Direct routing |
| System-wide virtual NIC (`100.x.y.z` everywhere) | No | Yes |
| Automatic `*.ts.net` browser routing (per-user PAC) | Planned (Phase 4) | Built-in |
| Embedded localhost dashboard | Opt in with `-ui` | Built-in |
| Windows system tray | Planned (Phase 4) | Built-in |
| Single portable executable (~19 MB) | Yes | No |

---

## Roadmap

Development is organized into six logical phases (Passes 0–9) in [docs/ROADMAP.md](docs/ROADMAP.md):

- **Phase 0 — Foundation & Baseline (`v0.1`, Done — Pass 0):** Repository scaffold, v0.1 baseline, slim modular build scripts, ADRs.
- **Phase 1 — Core Architecture & Hardening (`v0.2`, Done — Passes 1–2):** Modular `internal/` packages, loopback/Host/Origin security guards, fail-fast pre-bind validation, opt-in `-private` relay-only mode, state lockfile, redirect/cookie rewriting, pooled HTTP transport & timeouts, RFC 9110 proxy hygiene, graceful shutdown, and unit tests.
- **Phase 2 — Power-User Networking, Profiles & Diagnostics (`v0.3`, Done — Passes 3–4):** Dual SOCKS5+HTTP proxy mux, reverse `-expose`, `-exit-node`, `-preserve-host` for DPoP apps, saved JSON profiles (Windows/Linux/macOS), cleaner first-run login/log hygiene + `-open`, and direct-vs-DERP `-peers` & `-ping`.
- **Phase 3 — Live Control Plane & Embedded Dashboard (`v0.4`, Done — Passes 5–6):** Live runtime tunnel manager, CSRF/DNS-rebinding-hardened localhost JSON API, and embedded web dashboard (`//go:embed`, no Electron).
- **Phase 4 — Desktop Companion (Windows & Linux) & Optional PAC (`v0.5`, Passes 7–8):** Zero-CGo Windows tray + Linux zero-root autostart (`systemd --user` / XDG) & tray/headless parity, single-instance handoff, and crash-safe per-user PAC routing (`*.ts.net` and `100.64.0.0/10`).
- **Phase 5 — Cross-Platform CI, Releases & Documentation (`v1.0`, Pass 9):** Automated CI + size reporting, tag-driven multi-arch GitHub Releases with checksums, and complete Windows & Linux user guides.

---

## Disclaimer & License

`taildock` is an independent, unofficial open-source project built on Tailscale's open-source `tsnet` library. It is not affiliated with, sponsored by, or endorsed by Tailscale Inc. "Tailscale" is a registered trademark of Tailscale Inc.

Released under the [MIT License](LICENSE).
