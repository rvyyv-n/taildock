# Using taildock

Start with the [Windows and Linux quickstart](QUICKSTART.md) or [build from source](../README.md#build-and-run). The examples use `taildock` on your PATH. If you're running from the repository root, substitute `.\dist\taildock.exe` on Windows or `./dist/taildock` on macOS and Linux.

To install the executable in your user account, run `.\scripts\build.ps1 -Slim -Install` on Windows or `bash scripts/build.sh --slim --install` on macOS and Linux. Both scripts write to `$HOME/.local/bin`. Add that directory to your PATH if needed.

Run one taildock command at a time. To keep several tunnels open, combine their flags in one command or use the dashboard. Replace `workstation` with a peer's MagicDNS name or Tailscale IP.

## Sign in and check a connection

```sh
taildock -open -peers
taildock -ping workstation
```

The first command opens the sign-in link in your default browser if needed, lists peers, then exits. Omit `-open` to follow the printed link yourself. taildock remembers your login in its state directory.

The second command measures latency to a peer. A first reply through a DERP relay can give way to a direct connection. An idle peer has no active path to display. A successful ping confirms peer connectivity. The application must also be listening on the destination port and your tailnet rules must allow access.

## Forward a web app and SSH

```sh
taildock -http 8080=http://workstation:3000 -tcp 2222=workstation:22
```

Open [http://127.0.0.1:8080](http://127.0.0.1:8080) in a browser. In a second terminal, run `ssh -p 2222 user@127.0.0.1` with your username on the remote machine.

- **HTTP and WebSockets.** Use an `https://` destination for TLS between taildock and the upstream app. The local browser URL still uses HTTP. Add `-preserve-host` if the app needs the original Host header. Use `-rewrite-origin=false` to keep the original Origin header too.
- **Raw TCP.** Use `-tcp 3390=workstation:3389` for Remote Desktop or forward any other TCP service. Repeat `-http` and `-tcp` for additional ports.
- **Local access.** Both `8080` and `:8080` mean `127.0.0.1:8080`. An explicit non-loopback address can let other machines use your connection. taildock prints a warning when you select one.

## Use an app's proxy settings

```sh
taildock -proxy 1055
```

Set the app's HTTP or SOCKS5 proxy to `127.0.0.1` on port `1055`. Both protocols share the listener. With no flags and no default profile, running `taildock` starts this same proxy.

Try either command in another terminal. The `socks5h` scheme lets taildock resolve the peer name. In Windows PowerShell, use `curl.exe` for these examples.

```sh
curl --proxy http://127.0.0.1:1055 http://workstation:3000/
curl --proxy socks5h://127.0.0.1:1055 http://workstation:3000/
```

To require credentials, enable authentication in the dashboard's proxy editor or supply both `-proxy-user` and `-proxy-pass`. Command-line passwords can appear in shell history and process listings. Keep the listener on loopback because proxy authentication sends credentials without encryption between the app and taildock.

### Automatic browser routing

Start `taildock -desktop -proxy 1055` or add a proxy in the dashboard. Use a listener on `127.0.0.1` without credentials. Choose **Set up** under **Automatic browser routing** in the proxy row and confirm, or select **Automatic browser routing** in the tray. This is off by default and never saved in a profile.

> [!WARNING]
> This temporarily replaces your account’s proxy configuration. Apps that honor it send subdomains of `ts.net` and addresses in `100.64.0.0/10` through taildock. All other destinations connect directly, including sites that would normally use a corporate proxy. Leave it off if those connections must use your current proxy.

Windows uses the current user’s Internet Settings. GNOME uses gsettings and KDE uses the user’s kioslaverc file. Managed or read-only proxy settings can prevent activation. Only one taildock session per user can own these settings, even when sessions use different state directories.

The script is served on the dashboard’s loopback port at `/proxy.pac`. Compatible browsers can read the routing rules without the dashboard token. The script contains no credentials. Apps with their own proxy settings may ignore it. Use a full tailnet DNS name for matching.

Turn routing off before editing or stopping the proxy. Quitting restores the previous setting. After a crash, start taildock again under the same account to recover the previous setting. It preserves changes made outside taildock. If policy or a missing desktop tool prevents restoration, resolve the issue and restart taildock. Keep the private recovery journal until restoration succeeds. It is stored under `taildock/pac/journal.json` in the user configuration directory (on Windows, under `%LOCALAPPDATA%`) and can contain the previous PAC URL.

### Proxy a single shell command

With the proxy running, use a POSIX shell to give just one command the HTTP, HTTPS and loopback bypass settings.

```sh
env $(taildock -proxy-env -proxy 1055) curl http://workstation:3000/
```

This helper only prints environment assignments. The command uses the proxy for all HTTP and HTTPS destinations except loopback. The parent shell and desktop settings stay unchanged.

### Choose an exit node

```sh
taildock -proxy 1055 -exit-node home-exit
```

Use an approved exit node's name or Tailscale IP, or `auto:any` for automatic selection. The exit route applies to taildock's outbound traffic outside the tailnet. Clear the selection with `-exit-node=` or choose **None** in the dashboard.

## Share a local service with peers

```sh
taildock -hostname preview -expose 8080=127.0.0.1:3000
```

This reverses the direction of a forward. Authorized peers connect to port `8080` on the taildock node. taildock sends those connections to port `3000` on your machine. Use the node name or IP printed at startup.

For HTTPS, run `taildock -hostname preview -expose-tls 443=3000` instead. This requires MagicDNS and HTTPS certificates on your tailnet. taildock terminates TLS on the node's HTTPS name and forwards plaintext to the local service.

> [!WARNING]
> The service sees a local connection. Check its authentication and your tailnet access rules before sharing anything that trusts localhost.

## Manage a running session

```sh
taildock -ui -ui-port 0
```

Port `0` picks an available local port. Omitting `-ui-port` uses `8282`. The dashboard always binds to `127.0.0.1`. It starts without the implicit proxy on port 1055. Explicit flags and saved profile rules still apply.

Open the exact URL from the terminal. The part after `#` grants control of this session. The page removes it from the address bar and keeps it in memory. Reopen the original link after refreshing the page.

| View | What you can do |
|---|---|
| **Tunnels** | Create a forward, share, or proxy. Toggle a tunnel to start or stop it. Use the pencil to edit or delete it. |
| **Peers** | Search by name or IP, ping a peer, or start a tunnel with its address filled in. |
| **Activity** | Inspect the latest 256 events in memory. Filter or pause the display while traffic continues. |

Editing a running tunnel closes its current connections. The other tunnels stay up. Closing the browser leaves taildock running. Press **Ctrl+C** in the terminal to stop it.

## Use the desktop companion

Double-click taildock.exe in Windows Explorer or run `taildock -desktop`. Click the icon to open the dashboard. Use its menu to toggle individual listeners or quit. Windows and Linux use the same running rules as the dashboard. Linux needs a StatusNotifier host for the icon. Without a tray, an interactive desktop launch tries the default browser and prints the private dashboard link. Use `-desktop -no-tray` for just the printed link, or keep using the CLI without desktop mode.

Launching with `-desktop` or `-ui` again for the same state directory asks the owner to open its dashboard. This does not apply new flags or switch profiles. Use the same `-config` and `-profile` if the profile selects a different state directory. A headless owner still reports a lock conflict.

### Connect at sign-in

Save a profile first. If it specifies a state directory, use an absolute path. Run these commands from the copy of taildock you intend to keep.

```sh
taildock -autostart enable -profile work
taildock -autostart disable
```

The first command adds a shortcut in your Windows Startup folder or a Linux XDG autostart entry. On Linux, `taildock -autostart systemd -profile work` selects a systemd user service instead. The second command removes taildock's sign-in entry. Neither command starts a connection or changes a running session.

The launcher stores the executable path, config path and profile name. It reads that profile again at sign-in without opening the browser. A missing or invalid selection leaves all tunnels off. Sign-in errors appear in the terminal or user service log, with a desktop notification when available. If authentication is required, open the dashboard from the tray or launch the same desktop profile again.

Offline startup waits for connectivity. During an interruption, enabled listeners remain in place so new connections work when the path returns. Reconnect any interrupted client sessions. Manually stopped rules stay off until you start them or reload the profile.

## Save and reuse profiles

Choose **Save profile** to update the active profile or create a new one. Saving records the running tunnels and exit selection. Stopped rules remain available only for this session. All running HTTP tunnels must share the same **Preserve Host** and **Rewrite Origin** settings to fit in one profile.

A new profile leaves the default selection unchanged. To start the dashboard with a profile named `work`, run `taildock -ui -profile work`. Omit `-ui` to run the same tunnels from the terminal.

### Edit the JSON file

| Platform | Default configuration file |
|---|---|
| Windows | `%LOCALAPPDATA%\taildock\config.json` |
| macOS | `~/Library/Application Support/taildock/config.json` |
| Linux | `$XDG_CONFIG_HOME/taildock/config.json` or `~/.config/taildock/config.json` |

For example, this file starts a web forward and SSH by default. Run `taildock -profile browser` to use the proxy instead.

```json
{
  "default": "work",
  "profiles": {
    "work": {
      "hostname": "work-bridge",
      "http": ["8080=http://workstation:3000"],
      "tcp": ["2222=workstation:22"]
    },
    "browser": {
      "proxy": "1055",
      "private": true
    }
  }
}
```

- **Overrides.** Explicit flags take precedence. For example, `taildock -profile work -tcp 3390=workstation:3389` replaces the entire TCP list and keeps the HTTP forward. Arrays are used for `http`, `tcp`, `expose`, and `expose-tls`.
- **File selection.** Use `-config` with a path to an existing JSON file. Use `-config=` to disable loading and saving profiles for this run. An explicit `"proxy": ""` disables the fallback proxy in a profile with no other listeners.
- **Diagnostics.** Running `-peers` or `-ping` alone inherits the profile's node settings and skips saved listeners and shares.
- **Credentials.** Profiles can expose services and store proxy passwords in plaintext. Only load files you trust and restrict access to your user account.

## Privacy and local state

Use `taildock -private -ui` to relay peer traffic through DERP and reduce the device information shared with peers. This can increase latency. Peers still see your tailnet IP and chosen node name. Tailscale's coordination and relay servers can see the source IP. See the [privacy trade-offs](DECISIONS.md#adr-0006-opt-in-privacy--relay-only-mode--private).

Login state normally lives alongside the default configuration file. Profiles share that login unless you choose a separate `-state-dir`. Protect that directory as you would a signed-in device.

## Troubleshooting

| Symptom | What to check |
|---|---|
| The dashboard rejects the link | Use the complete link from the current terminal session. Keep `127.0.0.1` in the URL. The server rejects a `localhost` alias. |
| A port is already in use | Choose a different local port. For the dashboard, use `-ui-port 0`. |
| The state directory is locked | Another instance is using that login. Use its dashboard or stop it before starting a new instance. |
| A peer responds to ping but the app fails | Check the service port, the address it listens on, the URL scheme, and the tailnet access rules. |
| You need more detail | Run `taildock -h` for all flags or add `-verbose` for debug logs. Remove sensitive addresses, tokens, and login links before posting logs. |

Before uninstalling, run `taildock -autostart disable` if you enabled sign-in startup. Turn off automatic browser routing and quit taildock. If it crashed while routing was on, launch it again to restore your proxy settings and check for errors before removing the executable. Keep your configuration and state directory if you plan to reuse the profiles and login. Removing the entire directory also deletes any profiles stored there.
