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
  - Browser auto-routing uses a local PAC script registered only with explicit consent in per-user Windows `HKCU` Internet Settings or Linux desktop settings. [ADR-0011](#adr-0011-per-user-automatic-proxy-configuration) covers backup, restoration and startup recovery.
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

## ADR-0009: Live sessions and the localhost control boundary

- **Status:** Accepted
- **Date:** 2027-01-02
- **Scope:** Opt in with `-ui` and choose the loopback port with `-ui-port`. Keep the existing headless path and diagnostic commands. Start the control listener before waiting for sign-in. Only expose mutations after the node and initial rules are ready. One process owns one state lock, one node and one shared transport. No desktop integration.
- **Ownership:** Serialize mutations, including shutdown and saves. Give each rule a stable session ID and each running instance its own cancellation and wait group. Stop accepting, close connections and join workers before reclaiming a port. Data-plane workers use atomic counters and an independently locked, fixed-capacity event ring with bounded entries. They never need the mutation lock to exit. Readers get copies. Stop API work and drain rules before closing transport and node.
- **Failures:** Validate with the CLI parsers and pre-bind before replacing a working listener where possible. For a same-port replacement, drain first and restore the original on failure. Report failed restoration as stopped. Reject new work during shutdown. Unwind partial startup in reverse ownership order.
- **Persistence:** Edits apply to the session. Explicit save snapshots running rules and exit selection to the active named JSON profile or a new named profile. Stopped rules stay available for this session only. Store an explicit empty proxy when disabled. Preserve unrelated settings, profiles and default selection. Validate before replacing via a private temporary file in the same directory. Never silently write overrides, change the default profile or accept a path from the browser.
- **Threat model:** Other websites can send requests to loopback. Other local processes can reach its port. Bind only IPv4 127.0.0.1, require the exact Host including port and reject any foreign or ambiguous Origin on all routes. Never enable CORS. Require an unpredictable per-run bearer token for every API read and write, even without Origin. Deliver it in the terminal URL fragment, never via a public endpoint, query string or cookie. Use strict verbs, bounded JSON and timeouts. Keep secrets out of events and proxy passwords out of responses. Login links belong only in authenticated status. Serve static assets with a restrictive CSP, no framing, caching or referrer leakage. A compromised browser or user account is outside this boundary.
- **Checks:** Exercise competing mutations, live traffic, cancellation, bind failures, save/reload and ring overflow under the race detector. Test exact Host, Origin, token and method checks, body limits, initial login and readiness, and preservation of headless flag and profile behavior.

## ADR-0010: Desktop sessions and recovery

- **Scope.** The desktop uses the same process, login, local API and live rules as the CLI. Windows Explorer launches and explicit desktop starts enable the dashboard. Terminal invocations keep their defaults. A missing tray host must leave an accessible dashboard or a useful error. The tray shows connection state, opens the dashboard, toggles current rules and quits. It never displays secrets.
- **Ownership.** The state lock gates startup. A second interactive launch may ask the owner to open its own dashboard. A private, short-lived rendezvous in the state directory carries no dashboard URL or API token. Only the owner chooses the URL. A headless lock conflict keeps the existing diagnostic.
- **Startup.** Autostart requires an explicit user choice. Save only executable, profile selection and necessary paths in user-owned launch settings. Resolve the named profile on every start. A missing or invalid choice fails closed. Never substitute a different profile or implicitly expose services.
- **Recovery.** Keep one node and retain live rules during connectivity loss. Rely on tsnet for path recovery. Bound transient retries with cancellable backoff. Preserve manual stops and communicate sign-in needs. Stop tray actions, session services and listeners before releasing the lock. Exercise conflicting launches, invalid selections, offline recovery, shutdown races, and cross-platform builds with isolated state.

### Desktop implementation boundaries

- Keep terminal flags unchanged. An Explorer launch with no arguments or an explicit desktop request enables the local dashboard. Only interactive launches may open a browser. Sign-in uses a named profile and never substitutes the default.
- Use the existing dark tile and white arch, with a green, amber or neutral indicator and a text equivalent. Native menus show status, Open dashboard, checkable protocol/listener rows and Quit. Exclude targets, usernames and URLs. A failed action leaves the actual check state intact.
- A single worker polls the manager and serializes tray requests. The Windows message pump owns its thread and native resources. Linux exports a StatusNotifierItem on a private connection to the user's session bus. Menu callbacks only enqueue actions. A separate Windows session window restores settings synchronously on confirmed logoff, even when the tray is disabled. Cancel and join the worker before draining the manager.
- Check native adapters independently of real settings. Exercise D-Bus with an isolated watcher, stale menu events, multiple launches, network loss and login cancellation. Cross-compilation alone cannot verify native rendering or logoff.

## ADR-0011: Per-user automatic proxy configuration

- **Consent.** An authenticated dashboard action or explicit tray action enables routing for this session. The saved profile, sign-in launcher and CLI defaults never enable it. Require a live IPv4 loopback proxy without credentials. Keep every other destination DIRECT. No DNS queries in PAC matching.
- **Ownership.** The session manager serializes activation with proxy edits and refuses to stop, delete or replace the listener while in use. Only the exact loopback PAC path may serve a script without a bearer token, behind the existing Host and Origin checks. It contains no credentials. Shut down routing before the proxy and dashboard listeners.
- **Durability.** Use one per-user lock across state directories and a private, atomically published journal before any write. Check policy and writability first. Record the backend, previous values and exact intended values. On disable, failure, logoff, exit or next launch, restore only fields still owned by this transaction. Preserve later edits and keep recovery data if restoration fails. Never adopt or overwrite an unreadable journal. Refresh the desktop on startup recovery before clearing the journal, even if the prior process stopped between restoration and notification.
- **Checks.** Use isolated backends for denied policy, partial writes, previous PAC restoration, foreign edits, conflicting sessions and crash recovery. Exercise the actual generated script, protected mutations, active proxy guards, and cancellation. Native desktop validation and an independent safety review remain release gates.

## ADR-0012: Portable release builds

- Use one slim tag list for local builds and the Linux packaging job. Keep target names stable within each release. Embed the requested version and checked-out commit using Go linker flags, trim paths and omit automatic VCS stamping so checkout paths and local state don't affect the files.
- Test each desktop OS on a native runner. Build the six distributable binaries together and verify their SHA-256 manifest before handing them to a separate publish job. Report size increases as warnings.
- Only a tag push can reach the write-enabled job. Recheck the downloaded files and tag commit before publishing. A checksum detects a changed download but doesn't authenticate the publisher. Code signing remains outside this workflow.
