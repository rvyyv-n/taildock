# taildock

<picture>
  <source media="(prefers-color-scheme: light)" srcset="assets/logo-light.svg">
  <img src="assets/logo.svg" width="125" alt="taildock logo">
</picture>

[![Platforms](https://img.shields.io/badge/Platform-Windows%20%7C%20macOS%20%7C%20Linux-blue.svg)](#build-and-run)
[![Go](https://img.shields.io/badge/Go-1.27.4-00ADD8.svg)](go.mod)
[![Powered by tsnet](https://img.shields.io/badge/Tailscale-tsnet-24292f.svg)](https://pkg.go.dev/tailscale.com/tsnet)
[![License](https://img.shields.io/badge/License-MIT-orange.svg)](LICENSE)

**taildock** connects your apps to a Tailscale network from a single executable on **Windows, macOS, and Linux**. Run it as a standard user, sign in, and open a private web app or SSH session through a local port. No administrator privileges, network driver, or system service required.

## What taildock solves

Your home server runs a web app at `workstation:3000`, but you can't install a VPN client on your laptop. Once you've [built taildock](#build-and-run) and put it on your PATH, you can give the app a local address with one command.

```sh
taildock -http 8080=http://workstation:3000
```

Follow the sign-in link, then open **[http://127.0.0.1:8080](http://127.0.0.1:8080)**. taildock forwards requests from that address to the web app over your tailnet. Other apps keep using their usual network connection.

## Highlights

- **Live dashboard.** Add, edit, start, or stop tunnels without reconnecting. Check traffic, inspect recent errors, and save a working setup as a profile.
- **Web and TCP forwarding.** Open HTTP, HTTPS, and WebSocket apps in a browser, or connect an existing SSH, RDP, or database client to a local port.
- **One proxy port.** Use HTTP, HTTPS CONNECT, and SOCKS5 with optional username and password authentication. Choose an exit node for outbound traffic.
- **Reverse sharing.** Let authorized peers reach a service on your machine, with optional TLS termination on your tailnet hostname.
- **Peer diagnostics.** Check which devices are online, measure latency, and see whether a connection is direct or relayed.

## Build and run

You'll need [Go 1.27.4 or newer](https://go.dev/dl/) to build and a Tailscale account with access to the services you want to reach. Clone or download this repository, open a terminal in its root directory, and run the commands for your platform.

**Windows · PowerShell**

```powershell
.\scripts\build.ps1 -Slim
.\dist\taildock.exe -ui
```

**macOS and Linux**

```sh
bash scripts/build.sh --slim
./dist/taildock -ui
```

The executable in `dist/` includes the dashboard. You can copy it to another machine with the same OS and architecture. Go is only needed on the build machine.

1. Open the full dashboard link printed in the terminal. Select **Sign in to Tailscale** if prompted.
2. Open **Peers**, find your server, and choose **Tunnel**. For the example above, enter `8080` under **Listen address or port** and `http://workstation:3000` under **Destination**. Replace `workstation` with your server's name or Tailscale IP.
3. Choose **Create tunnel**, then open [http://127.0.0.1:8080](http://127.0.0.1:8080). Choose **Save profile** in the dashboard to reuse your setup.

Keep taildock running while you use the tunnels. Press **Ctrl+C** in the terminal to disconnect.

> [!IMPORTANT]
> Keep the dashboard link private. It contains the token that controls this session. If you refresh the page, reopen the full link from the terminal.

## Compatibility

taildock runs as its own node on your tailnet. Apps use a forwarded port or an explicitly configured proxy. Starting taildock leaves system routes and DNS settings alone.

Local ports listen on `127.0.0.1` by default. SOCKS5 supports TCP connections only. You can run all tunnels from the command line and leave the dashboard off.

## Documentation

- [Command-line examples, profiles, and troubleshooting](docs/USAGE.md)
- [Roadmap and tested platforms](docs/ROADMAP.md)
- [Architecture and privacy decisions](docs/DECISIONS.md)

## License and credits

taildock is released under the [MIT License](LICENSE). It is an independent, unofficial project built on Tailscale's [tsnet](https://pkg.go.dev/tailscale.com/tsnet) library. It is not affiliated with, sponsored by, or endorsed by Tailscale Inc.
