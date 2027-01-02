# Build and release taildock

## What CI checks

Pull requests, pushes to main and manual runs test the code and package six slim binaries. A manual run is safe to use for a rehearsal, even on a tag. Only a pushed release tag can publish.

The test job runs vet, JavaScript syntax checks and Go tests on Windows, Linux and macOS. Linux and macOS also run the race detector. Linux tests the tray against a private D-Bus session. Windows and macOS exercise their native build scripts.

The packaging job runs the slim tests, cross-compiles on Linux with CGO disabled, checks the Linux binary's version and reports each file's size in the job summary. The warning thresholds are 22 MiB on Windows and macOS and 28 MiB on Linux for either architecture. A warning calls for checking dependencies and build flags. It doesn't fail CI.

## Rehearse locally on Linux

Use the Go version in go.mod, Node.js, Bash, Git and GNU coreutils. Run from a clean checkout. The version below is a local example. The script doesn't create a tag or contact GitHub Releases.

```sh
bash scripts/release.sh v0.0.0
cd dist/v0.0.0
sha256sum --check --strict SHA256SUMS
./taildock-linux-amd64 -version
```

Use the arm64 file on an ARM Linux host. Check the printed version and commit against the intended source. Without an argument the script writes a development build to `dist/dev`. Move an existing output directory aside before repeating the command. For a reproducibility check, build twice from the same commit with the same Go toolchain and compare both SHA256SUMS files.

All six files use the same [slim tags](../scripts/slim-tags.txt) as the local Bash and PowerShell builds. The filenames include the OS and architecture. The version, full commit, target and Go version are available through `-version`. Unstamped builds from the local build scripts show `dev` and `unknown` for the version and commit.

## Publish a release

1. Check the [remaining desktop tests](ROADMAP.md) in disposable user accounts. Confirm the reviewed commit is on main and the native CI jobs passed. Cross-compilation alone can't verify Windows sign-in, logoff or tray behavior.
2. After release approval, push a new tag on that commit in the form `vMAJOR.MINOR.PATCH`. Use decimal numbers without leading zeros. Don't push a tag for a rehearsal.
3. The workflow builds from the tag, runs the tests and passes the binaries and SHA256SUMS to the publish job. Only that job has write permission. It rechecks the hashes and tag commit before creating a GitHub Release with generated notes.
4. Download the published files into a fresh directory. Check all six hashes and run `-version` on each native target. On macOS use `shasum -a 256 -c SHA256SUMS`. The [quickstart](QUICKSTART.md) covers checking a single Windows or Linux download.

If publication fails, check the Actions log and look for an existing draft before retrying. Don't move an existing release tag or replace files people have already downloaded. Use a new patch version for changed binaries.
