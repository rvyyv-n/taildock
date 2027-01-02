# Run taildock on Windows or Linux

You'll need permission to add a device to your tailnet. To try a connection, pick a peer and a service you can access. The examples use a machine called `workstation` running SSH on port 22 and a web app on port 3000.

## Get the right file

Open [GitHub Releases](https://github.com/rvyyv-n/taildock/releases). Download the binary for your machine and `SHA256SUMS` from the **same release** into an empty folder. If there isn't a release yet, [build from source](../README.md#build-and-run) and run the binary in `dist`.

| Machine | Windows | Linux |
|---|---|---|
| Intel or AMD 64-bit (x64, x86_64) | taildock-windows-amd64.exe | taildock-linux-amd64 |
| ARM 64-bit (ARM64, aarch64) | taildock-windows-arm64.exe | taildock-linux-arm64 |

A matching checksum tells you the file matches the published download. It doesn't prove who published it. Stop if the checksum is missing or differs.

### Windows

Check **Settings > System > About > System type**. Open PowerShell in the download folder. Change `amd64` to `arm64` for an ARM device.

```powershell
$file = "taildock-windows-amd64.exe"
$hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $file -ErrorAction Stop).Hash
if ((Get-Content .\SHA256SUMS -ErrorAction Stop) -notcontains "$hash  $file") {
  throw "Checksum mismatch. Download the binary and SHA256SUMS again."
}
```

Once the check passes, rename the file and start the dashboard.

```powershell
Rename-Item -LiteralPath $file -NewName taildock.exe
.\taildock.exe -version
.\taildock.exe -ui
```

### Linux

Run `uname -m` to check your CPU. Open a terminal in the download folder. Change `amd64` to `arm64` for aarch64.

```sh
file=taildock-linux-amd64
awk -v file="$file" 'NF == 2 && $2 == file' SHA256SUMS | sha256sum --check --strict -
```

Continue only if the expected file says **OK**.

```sh
chmod +x "$file"
./"$file" -version
./"$file" -ui
```

## Connect

Open the full dashboard link printed in the terminal. Keep it private. Follow the login link, then approve the device if your tailnet requires approval. When the dashboard says **Connected**, look for your peer. Press Ctrl+C to stop the session before starting another command.

The examples below use `taildock` on your PATH. From the download folder, use `.\taildock.exe` on Windows or `./taildock-linux-amd64` on Linux. Use the filename for your CPU.

### Open a web app in a browser

```sh
taildock -http 8080=http://workstation:3000
```

Keep that terminal open and visit [http://127.0.0.1:8080](http://127.0.0.1:8080). Only this forward uses taildock. Your browser keeps its usual proxy settings. For several sites, see [app proxy settings](USAGE.md#use-an-apps-proxy-settings) or [automatic browser routing](USAGE.md#automatic-browser-routing).

### SSH into a peer

```sh
taildock -tcp 2222=workstation:22
```

In another terminal, replace `alex` with your remote username.

```sh
ssh -p 2222 alex@127.0.0.1
```

Check the host key against the remote machine's fingerprint before accepting it. SSH still handles authentication. Use a different local port for each machine so their host keys stay distinct.

### Connect T3 Code over SSH

Keep the TCP forward running. In your OpenSSH config (`~/.ssh/config` or `%USERPROFILE%\.ssh\config`), add an alias for the forwarded connection.

```sshconfig
Host work-taildock
    HostName 127.0.0.1
    Port 2222
    User alex
```

Test `ssh work-taildock` in a terminal first. Then open **Settings > Environments > Add environment > SSH** in T3 Code Desktop and enter `work-taildock`. Follow [T3 Code's remote access guide](https://t3.codes/docs/remote-access) for supported hosts and authentication. Closing taildock disconnects the forward.

## Managed computers and troubleshooting

**Can I use this on a work computer?** Ask IT whether personal executables, tailnet connections and local proxies are allowed. Running without admin rights doesn't grant permission. Leave automatic routing off when a company proxy is required. Its PAC script sends traffic outside the matching tailnet addresses directly.

**Why did Windows show a warning?** These builds have no publisher signature. [Microsoft Defender SmartScreen](https://learn.microsoft.com/en-us/windows/security/operating-system-security/virus-and-threat-protection/microsoft-defender-smartscreen/) can warn about unfamiliar downloads. Check the release source and checksum. If Windows blocks the file, ask IT to review it. Keep protection enabled.

**The dashboard works but the app doesn't.** Try `taildock -ping workstation` after stopping the running session. Check that the service is listening on the peer's tailnet address and that your access rules allow its port. A service bound only to the peer's localhost needs a separate [share](USAGE.md#share-a-local-service-with-peers).

**The browser stopped connecting after a crash.** Restart taildock under the same user account to restore the old settings. Keep the recovery file if a policy or desktop error blocks restoration. See [recovery instructions](USAGE.md#automatic-browser-routing).

**What stays on this machine?** Login state, saved profiles and any startup entry you chose to install. Protect those files. See [privacy and local state](USAGE.md#privacy-and-local-state) and [troubleshooting and removal](USAGE.md#troubleshooting).
