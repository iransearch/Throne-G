# ThroneCore local Windows builder

This branch includes a Windows builder for ThroneCore plus an IRSpeedy SGuard output mode.
It can also build the complete Qt application and matching Core for modern Windows x64.

Each build automatically downloads the current tip of `update/fc668b60-core-only-1.3.0-beta.1` from `https://github.com/iransearch/Throne-G.git`. This is the custom Core branch with the Hysteria 2.12.3 migration. The builder does not use or modify a source checkout beside it. A failed download stops the build; there is no fallback to cached or local source.

Both the downloaded checkout and the isolated build source are retained under `.core-builder/source-checkouts` inside the builder folder, not the Windows temporary directory. Each run gets a separate checkout. Downloads and toolchains remain cached under `THRONE_CORE_BUILDER_ROOT` or `.core-builder`. The selected Core commit is printed before compilation and at successful completion, and saved in `BUILD-INFO.txt`. The branch tip is selected once per run so all targets use the same commit.

The downloadable builder package contains only `build-core.cmd`, `build-thronebuilder.cmd`, `tools/`, and this guide. Git for Windows and network access are required. No Core source needs to be installed alongside the builder.

## ThroneBuilder.exe

Run `build-thronebuilder.cmd` once to compile `ThroneBuilder.exe` with the .NET Framework C# compiler that ships with Windows/.NET Framework.

The GUI offers three choices:

1. `ThroneCore - 3 target folders`
2. `SGuard - 4 files for IRSpeedyVPN`
3. `Full Throne - GUI + Core (Windows x64)`

The same choices are also available from `build-core.cmd` if you prefer the console menu.

## Full Throne GUI + Core

Re-run `build-thronebuilder.cmd` after updating the builder files to show the new option, or run `build-core.cmd --gui` directly.

Install Visual Studio 2022 Build Tools with Desktop development with C++ and a Windows SDK, CMake (standalone or the Visual Studio CMake component), 7-Zip, Git for Windows, and curl. The builder locates Visual Studio through vswhere and downloads Ninja 1.13.2, Qt 6.11.1 x64 and OpenSSL automatically. It does not install Visual Studio or CMake. Use `tools/Build-ThroneWindows.ps1 -ValidateOnly` to check for the required local tools without downloading or building.

The full build invokes the Core builder in modern-x64-only mode, then uses that exact downloaded checkout for the GUI. It never fetches a second, potentially newer GUI revision. Source remains under `.core-builder/source-checkouts` beside the builder; GUI build files and dependencies use the builder cache. The existing three-target Core and SGuard modes are preserved.

`ThroneBuilds` receives a separate portable folder and ZIP for each successful run, containing Throne.exe, ThroneCore.exe, libcronet.dll, updater.exe, BUILD-INFO.txt, SHA256SUMS.txt, and any needed Qt/OpenSSL DLLs. Both GUI and Core commit identifiers are recorded. No executable is built by downloading this builder package; compilation runs on your Windows machine.

## SGuard output

The SGuard option writes exactly these four executables to `SGuardBuilds`:

- `SGuard64.exe` - modern Windows x64
- `SGuard764.exe` - Windows 7 x64
- `SGuard732.exe` - Windows 7 x86
- `SGuard32.exe` - copy of the Windows 7 x86 Core for the existing IRSpeedy naming scheme

The SGuard modern x64 build intentionally omits `with_naive_outbound`, so `libcronet.dll` is not part of the IRSpeedy output.
The builder also verifies that `SGuard64.exe -h` exposes `--probe-mode` before reporting success.

## ThroneCore output

The original three-target mode is unchanged and writes below `CoreBuilds`:

| Directory | Target |
| --- | --- |
| `windows-amd64` | Modern Windows x64 |
| `windowslegacy-amd64` | Windows 7 x64 |
| `windowslegacy-386` | Windows 7 x86 |

The original modern ThroneCore package includes `libcronet.dll`. `SHA256SUMS.txt` and `BUILD-INFO.txt` record the generated file hashes and pinned source/toolchain versions.

## Requirements

1. Windows.
2. Git for Windows available in `PATH`.
3. At least 5 GB free disk space.
4. .NET Framework 4.x only if you want to compile/use `ThroneBuilder.exe`; the console builders do not require the GUI executable.

Extract the complete package before starting `build-core.cmd`. Choose option 2 for SGuard. Keep the existing `.core-builder` cache when updating.

The builder checks `tools/go-proxy` first when that directory is included. This optional local module mirror contains original Go module archives and their metadata. The SGuard package includes the generator and Windows target dependencies used by its tested Core revision. Git still fetches the latest Core on each run. Missing toolchains, changed dependencies and additional GUI components can require network access.

Generator versions and checksums live in separate `tools/generators/protobuf` and `tools/generators/protorpc` modules. Installing the package paths without `@version` lets Go use those checksums when the checksum service is unreachable. The Core uses its own module files. Do not disable checksum verification.

## Put the cache on another drive

The cache defaults to `.core-builder` in the repository. To use another drive, set this once in Command Prompt:

```bat
setx THRONE_CORE_BUILDER_ROOT D:\ThroneCoreBuilder
```

Open a new Command Prompt or Explorer window after running `setx`, then launch the builder again.

If the official Go module proxy fails, the builder retries once with `https://goproxy.cn,direct` while retaining normal `go.sum` verification. You can instead set a trusted proxy explicitly:

```bat
setx THRONE_GO_PROXY https://your-trusted-go-proxy.example,direct
```

## Reproducibility and source safety

- Official Go `1.27.5` builds the modern target.
- The patched `go-legacy-win7 1.27.5-1` toolchain builds both Windows 7 targets.
- Both Go archives have pinned SHA-256 checksums. The builder checks the local Go versions and loads the selected Core module in read-only mode before installing generators. A version mismatch stops the build without retrying another module proxy.
- Protobuf and ProtoRPC sources are regenerated with pinned generator versions.
- The official Throne `go.mod` and `go.sum` select sing-box, Xray and Gecko support; the builder adds no dependency replacements.
- The builder copies Core sources into an isolated staging directory. It performs generation and compilation only inside that staging copy.
- No AppVeyor service, API, or agent is used.

When updating an existing builder, install the entire `tools` directory, including `generators`. Run `build-core.cmd --sguard` as usual. The launcher regenerates its temporary script and uses separate versioned toolchain directories. Keep the existing cache and system Go installation.

For script validation without downloads or compilation:

```powershell
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\tools\Build-ThroneCore.ps1 -ValidateOnly
powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\tools\Build-SGuard.ps1 -ValidateOnly
```

To test the two pinned installs from a local module mirror with empty module caches, run
`python tests/generator_modules.py --go <path-to-go.exe> --proxy tools/go-proxy`
from this branch. The test also checks that Go rejects a modified archive.

## Exact Core source identity

The builder embeds the full selected Core checkout commit and its source-only
modified flag with Go linker `-X` values, before protobuf generation and staging.
`-buildvcs=false` prevents the enclosing builder checkout from being reported as
the Core repository. All three targets use the same selected commit. Each output
is executed with `-build-info` and must report both exact stamps before packaging.
The running Core returns these values in its identity handshake. `BUILD-INFO.txt`
uses the same captured values. If the selected checkout changes or its metadata
cannot be read, the build stops rather than assigning the builder's commit.

Update the local builder's `tools` directory, then run the usual
`build-core.cmd --sguard`. This requires a Core source branch containing the
explicit buildidentity linker fields. App 1.4.14 already reads these fields and
needs no source change for this correction. Rebuild Core, then package its new
SGuard outputs with the app; old executables keep their old stamped metadata.
