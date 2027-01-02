# Architecture Decision Records

## ADR-0001: Project Name and Trademark Boundary

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Name the project, repository, and CLI binary `taildock` (`github.com/rvyyv-n/taildock`), rather than embedding the literal trademark "Tailscale" in the executable or repo name.
- **Rationale:**
  - "Tailscale" is a registered trademark of Tailscale Inc.; keeping the project name independent avoids implying official endorsement and keeps the project eligible for community directories.
  - Checked GitHub for collisions: `tsbridge`, `tailport`, `tailhop`, and `tailpocket` are already taken by existing Tailscale utilities; `taildock` is unoccupied.
  - Discoverability is handled via description, README, and GitHub topics ("Portable, zero-admin userspace client for Tailscale"), while keeping the CLI short and collision-free with the official `tailscale` CLI.
  - Every public surface (`README.md`, release notes) states clearly that `taildock` is an independent, unofficial project built on `tsnet`.

## ADR-0002: Pure Userspace `tsnet` Architecture (Zero-Admin Guarantee)

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Build `taildock` exclusively on `tailscale.com/tsnet` (userspace WireGuard + gVisor netstack) with no kernel TUN driver, Windows service, or elevated installer.
- **Rationale:**
  - Target environments include standard-user Windows laptops where UAC elevation is unavailable and WSL is not installed.
  - `tsnet` provides real end-to-end WireGuard encryption, direct UDP NAT traversal, DERP relay fallback, and MagicDNS inside an ordinary user process.
- **Trade-offs:**
  - No OS-wide virtual network interface (`100.x.y.z` is not directly routable by arbitrary apps without a local forward, proxy, or PAC rule) and no ICMP ping.

## ADR-0003: Modular Slim Builds and Disabled Telemetry by Default

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Ship slim/release builds via `scripts/build.ps1 -Slim` and `scripts/build.sh --slim` using `-trimpath`, `-ldflags="-s -w"`, and Tailscale's `ts_omit_*` build tags, including `ts_omit_logtail`.
- **Rationale:**
  - Measured on `tailscale.com v1.106.8`: default build is `31.49 MB`, stripped is `21.88 MB`, and stripped + `ts_omit_*` is `17.20 MB` (-45.4%).
  - Drops unused subsystems (embedded web client, AWS/Kube/BGP/Drive/SSH/Taildrop/TPM/Linux-only packages) while keeping `netstack`, `nattraversal`, `udptransport`, `portmapper`, `dns`, `ipnbus`, `gro`, `useproxy`, `useroutes`, `useexitnode`, and `cachenetmap`.
  - Omitting `logtail` prevents `tsnet` from writing `tailscaled.log.conf` and uploading background operational logs to `log.tailscale.com`.

## ADR-0004: Loopback-First Security Invariant & Optional Per-User PAC Constraints

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:**
  - All local listeners (forwards, SOCKS5/HTTP proxy, embedded dashboard API) default strictly to `127.0.0.1` and reject accidental wildcard shorthand (`:port` normalizes to `127.0.0.1:port`).
  - Future browser auto-routing (Phase 4 / Pass 8) will be opt-in and implemented via a local PAC script registered only under per-user Windows `HKCU` Internet Settings, with mandatory backup/restore on exit and stale-state recovery on startup.
- **Rationale:**
  - Unauthenticated listeners bound to `0.0.0.0` would expose the user's private tailnet to the entire local Wi-Fi/LAN.
  - Per-user `HKCU` PAC routing requires zero admin rights and scopes routing strictly to `*.ts.net` and `100.64.0.0/10` while leaving normal internet traffic `DIRECT`, but must never leave a user with broken browser networking if the app crashes or Group Policy locks proxy settings.

## ADR-0005: Single-Binary Go + Embedded Web UI + Native Tray (No Electron)

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Deliver desktop UI capabilities (Phases 3–4, Passes 5–8) as an embedded lightweight web dashboard (`//go:embed`) paired with a zero-CGo native system tray inside the same ~18 MB Go executable, rather than bundling Electron or WebView2 wrappers.
- **Rationale:**
  - Preserves true single-file portability (copy one `.exe`, double-click or run from terminal), low memory usage, and fast startup on modest laptops.
  - Keeps headless CLI usage first-class alongside the tray/dashboard mode.

## ADR-0006: Opt-In Privacy / Relay-Only Mode (`-private`)

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Provide an opt-in `-private` runtime flag (and profile setting in Pass 4) that hides the user's public IP, local LAN IPs, real OS hostname, and machine fingerprint from tailnet peers by forcing DERP-only relaying (`TS_DEBUG_ALWAYS_USE_DERP`, `TS_DEBUG_OMIT_LOCAL_ADDRS`, `TS_DISABLE_PORTMAPPER`) and scrubbing `tailcfg.Hostinfo` via `hostinfo.RegisterHostinfoNewHook`.
- **Rationale:**
  - Standard Tailscale NAT traversal discovers and distributes public STUN/UPnP endpoints and local LAN IPs to peers so WireGuard can connect directly over UDP; when connecting to third-party or shared-in peers, users may prefer not to expose their home/public IP or real Windows computer name.
  - Implementing this as a runtime flag inside the single binary avoids maintaining a separate relay-only build while preserving fast direct UDP by default for users connecting strictly to their own devices.
- **Known limits & trade-offs:**
  - All peer traffic traverses Tailscale DERP relays over TLS/TCP 443 (higher latency and lower peak throughput than direct UDP).
  - Tailscale's own control and DERP servers still observe the connection source IP unless routed over a VPN.
  - Peers still see the chosen node hostname, Tailscale `100.x.y.z` IP, Tailscale account identity (for shared nodes), and the node's nearest DERP relay region (rough geographic region, not IP or ISP).

## ADR-0007: Tailnet listeners and slim TLS support

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Bind reverse shares with `tsnet.Server.Listen` or `ListenTLS` and dial the local service over the host's loopback interface. Reserve the host's pre-bound listeners for outbound forwarding and the proxy.
- **Rationale:** A tailnet listener needs no new host network port. Tailscale access rules determine who can reach it. A local service may trust loopback clients, so sharing it is an explicit opt-in.
- **Build impact:** Keep the ACME certificate feature in both slim builds. With `ts_omit_acme`, `ListenTLS` can create a listener but the first handshake cannot retrieve a certificate. The dedicated listener works with `ts_omit_serve` and `ts_omit_logtail`. TLS requires MagicDNS and HTTPS certificates on the tailnet.

## ADR-0008: Profile precedence and diagnostic commands

- **Status:** Accepted
- **Date:** 2027-01-02
- **Decision:** Read named JSON presets from the per-user configuration directory or an explicit file. Apply explicit flags over the selected profile before validating the combined settings. Replace each repeated list as a unit. Keep Tailscale state separate from the preset file.
- **Rationale:** Reusing the CLI validation keeps warnings, port conflicts and loopback defaults consistent. Replacing a list prevents a command-line override from silently retaining additional shares of the same kind. Diagnostic commands start only explicitly requested listeners and retain authentication for an explicitly requested proxy.
- **Trade-offs:** Passwords saved in JSON are plaintext. Users must protect the file. Selecting a different profile reuses the same login unless it selects a different state directory.
