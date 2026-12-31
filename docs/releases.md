# Development snapshots

## Reuse a development build

For a local install, follow the [README](../README.md#start-a-migration).
To test a specific commit without a Go toolchain, open the repository's
[CI runs on main](https://github.com/atlassian-labs/jsm-ops-migrator/actions/workflows/ci.yml?query=branch%3Amain+event%3Apush)
and choose a successful push for that commit. Download the
`jsm-ops-migrator-snapshot-<commit>-<attempt>` artifact and unzip it.
CI keeps these artifacts for 14 days. Pull requests and nightly builds
check the packages without uploading them.

Snapshots are unsigned development builds. Use a trusted run and check its
commit before downloading. The SHA-256 checksums detect damaged files.
They do not authenticate the publisher.

1. In the unzipped folder, run `shasum -a 256 -c checksums.txt` on macOS or
   `sha256sum -c checksums.txt` on Linux. On Windows, compare
   `Get-FileHash .\<archive>.zip -Algorithm SHA256` with its entry in `checksums.txt`.
2. Choose the archive for your operating system and CPU. Use `darwin` for macOS,
   `linux` for Linux or `windows` for Windows. Choose `amd64` for Intel or AMD
   x86-64, or `arm64` for Apple silicon or other 64-bit ARM machines.
3. Extract the archive. Run `./jsm-ops-migrator docs users` on macOS or Linux,
   or `.\jsm-ops-migrator.exe docs users` on Windows. The guide opens offline.
   Keep the executable in a directory on your `PATH` to reuse it across runs.
   If your OS blocks unsigned builds, use the source install.

## Build all six packages locally

Use the Go version in [go.mod](../go.mod), GoReleaser 2.18.3 and Syft 1.58.0.
Start from a clean checkout so the commit in each filename identifies the source.
The `--clean` option replaces the contents of `dist/`.

```sh
goreleaser check
goreleaser release --snapshot --clean
(cd dist && shasum -a 256 -c checksums.txt)
```

Each archive contains the CLI, license, notice and provenance. Syft generates
an SPDX software bill of materials beside each archive. The checksum file covers
all six archives and their six bills of materials. The build excludes the
separate test fixture tool.

Publishing is disabled in [GoReleaser](../.goreleaser.yaml). The CI workflow
uses read-only repository permissions. Pushing a tag does not publish binaries.
