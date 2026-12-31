[CmdletBinding()]
param(
    [string]$BuildRoot,
    [string]$OutputDirectory,
    [ValidateRange(1, 16)]
    [int]$Parallelism = 2,
    [switch]$ValidateOnly,
    [switch]$ModernOnly
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$ModernGoVersion = '1.27.5'
$ModernGoSha256 = 'd32fac0b088b92c35df5c230fd5e8a71f3b68c5196c5c53dd349cbcb989e1847'
$LegacyGoVersion = '1.27.5-1'
$LegacyGoSha256 = '41fe4b3a2cb85512b78b074b66f40cac5712bc1fa3b37c0cb4c9d371b9416db2'
$ProtocVersion = '31.1'
$GeneratorRoot = Join-Path $PSScriptRoot 'generators'
$script:GoProxyPrefix = ''
$BaseTags = 'with_clash_api,with_gvisor,with_quic,with_wireguard,with_utls,with_dhcp,with_tailscale,with_openvpn,with_openconnect,badlinkname,tfogo_checklinkname0'
$script:AllowGoProxyFallback = $false
$script:GoProxyFallbackUsed = $false

$RepoRoot = Split-Path -Parent $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($BuildRoot)) {
    if (-not [string]::IsNullOrWhiteSpace($env:THRONE_CORE_BUILDER_ROOT)) {
        $BuildRoot = $env:THRONE_CORE_BUILDER_ROOT
    } else {
        $BuildRoot = Join-Path $RepoRoot '.core-builder'
    }
}
if ([string]::IsNullOrWhiteSpace($OutputDirectory)) {
    $OutputDirectory = Join-Path $RepoRoot 'CoreBuilds'
}

$BuildRoot = [IO.Path]::GetFullPath($BuildRoot)
$OutputDirectory = [IO.Path]::GetFullPath($OutputDirectory)
$DownloadsDirectory = Join-Path $BuildRoot 'downloads'
$ToolchainsDirectory = Join-Path $BuildRoot 'toolchains'
$ToolsDirectory = Join-Path $BuildRoot 'tools'
$ModuleCache = Join-Path $BuildRoot 'go-mod-cache'
$BuildCache = Join-Path $BuildRoot 'go-build-cache'
$TemporaryDirectory = Join-Path $BuildRoot 'tmp'
$StagingDirectory = Join-Path $BuildRoot 'staging'

function Write-Step([string]$Message) {
    Write-Host "`n==> $Message" -ForegroundColor Cyan
}

function Invoke-Native {
    param([string]$FilePath)
    $nativeArguments = @($args)
    & $FilePath @nativeArguments
    if ($LASTEXITCODE -ne 0) {
        throw "Command failed with exit code $LASTEXITCODE`: $FilePath $($nativeArguments -join ' ')"
    }
}

function Invoke-Go {
    param([string]$GoExecutable)
    $goArguments = @($args)
    try {
        Invoke-Native $GoExecutable @goArguments
    } catch {
        if (-not $script:AllowGoProxyFallback -or $script:GoProxyFallbackUsed) {
            throw
        }
        $script:GoProxyFallbackUsed = $true
        $env:GOPROXY = $script:GoProxyPrefix + 'https://goproxy.cn,direct'
        Write-Warning 'Go command failed. Retrying with the alternate module proxy and normal go.sum verification.'
        Invoke-Native $GoExecutable @goArguments
    }
}

function New-Directory([string]$Path) {
    if (-not (Test-Path -LiteralPath $Path)) {
        New-Item -ItemType Directory -Path $Path -Force | Out-Null
    }
}

function Test-IsChildPath([string]$Path, [string]$Parent) {
    $fullPath = [IO.Path]::GetFullPath($Path).TrimEnd('\')
    $fullParent = [IO.Path]::GetFullPath($Parent).TrimEnd('\')
    return $fullPath.StartsWith($fullParent + '\', [StringComparison]::OrdinalIgnoreCase)
}

function Remove-BuilderDirectory([string]$Path) {
    if (-not (Test-Path -LiteralPath $Path)) {
        return
    }
    if (-not (Test-IsChildPath $Path $BuildRoot)) {
        throw "Refusing to remove a directory outside the builder root: $Path"
    }
    Remove-Item -LiteralPath $Path -Recurse -Force
}

function Get-Sha256([string]$Path) {
    return (Get-FileHash -LiteralPath $Path -Algorithm SHA256).Hash.ToLowerInvariant()
}

function Download-File {
    param(
        [Parameter(Mandatory = $true)][string]$Uri,
        [Parameter(Mandatory = $true)][string]$Destination,
        [string]$Sha256
    )

    if (Test-Path -LiteralPath $Destination) {
        if ([string]::IsNullOrWhiteSpace($Sha256) -or (Get-Sha256 $Destination) -eq $Sha256.ToLowerInvariant()) {
            Write-Host "Using cached download: $Destination"
            return
        }
        Remove-Item -LiteralPath $Destination -Force
    }

    New-Directory (Split-Path -Parent $Destination)
    $partial = "$Destination.download"
    if (Test-Path -LiteralPath $partial) {
        Remove-Item -LiteralPath $partial -Force
    }

    Write-Host "Downloading $Uri"
    [Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
    for ($attempt = 1; $attempt -le 3; $attempt++) {
        $client = New-Object Net.WebClient
        try {
            if ($null -ne $client.Proxy) {
                $client.Proxy.Credentials = [Net.CredentialCache]::DefaultNetworkCredentials
            }
            $client.DownloadFile($Uri, $partial)
            break
        } catch {
            if (Test-Path -LiteralPath $partial) {
                Remove-Item -LiteralPath $partial -Force
            }
            if ($attempt -eq 3) {
                throw
            }
            Write-Warning "Download attempt $attempt failed. Retrying..."
            Start-Sleep -Seconds (2 * $attempt)
        } finally {
            $client.Dispose()
        }
    }

    if (-not [string]::IsNullOrWhiteSpace($Sha256)) {
        $actual = Get-Sha256 $partial
        if ($actual -ne $Sha256.ToLowerInvariant()) {
            Remove-Item -LiteralPath $partial -Force
            throw "Checksum mismatch for $Uri. Expected $Sha256, received $actual."
        }
    }
    Move-Item -LiteralPath $partial -Destination $Destination
}

function Expand-ZipFresh([string]$Archive, [string]$Destination) {
    Remove-BuilderDirectory $Destination
    New-Directory $Destination
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    [IO.Compression.ZipFile]::ExtractToDirectory($Archive, $Destination)
}

function Find-GoExecutable([string]$Root) {
    $go = Get-ChildItem -LiteralPath $Root -Recurse -Filter go.exe -File |
        Where-Object { $_.FullName -match '\\bin\\go\.exe$' } |
        Select-Object -First 1
    if ($null -eq $go) {
        throw "go.exe was not found below $Root"
    }
    return $go.FullName
}

function Set-GoEnvironment {
    param(
        [Parameter(Mandatory = $true)][string]$GoExecutable,
        [Parameter(Mandatory = $true)][string]$CacheSuffix
    )
    $goRoot = Split-Path -Parent (Split-Path -Parent $GoExecutable)
    $env:GOROOT = $goRoot
    $env:GOTOOLCHAIN = 'local'
    $env:GOWORK = 'off'
    $env:CGO_ENABLED = '0'
    $env:GOMODCACHE = $ModuleCache
    $env:GOCACHE = Join-Path $BuildCache $CacheSuffix
    $env:GOTMPDIR = $TemporaryDirectory
    $env:GOBIN = Join-Path $ToolsDirectory 'bin'
    $env:PATH = "$(Split-Path -Parent $GoExecutable);$env:GOBIN;$env:PATH"
    New-Directory $env:GOCACHE
    New-Directory $env:GOMODCACHE
    New-Directory $env:GOTMPDIR
    New-Directory $env:GOBIN
}

function Assert-CoreToolchain([string]$GoExecutable, [string]$ExpectedVersion) {
    Set-GoEnvironment -GoExecutable $GoExecutable -CacheSuffix 'host-tools'
    $actual = (Invoke-Native $GoExecutable env GOVERSION | Out-String).Trim()
    if ($actual -ne "go$ExpectedVersion") {
        throw "Expected go$ExpectedVersion at $GoExecutable, found $actual. Check the cached toolchain."
    }

    # Let the pinned Go binary validate the selected module before generation.
    # Use Invoke-Native so a version mismatch never triggers a proxy retry.
    Push-Location (Join-Path $RepoRoot 'core\server')
    try {
        Invoke-Native $GoExecutable 'list' '-mod=readonly' '-m' | Out-Null
    } catch {
        throw "$actual could not load core/server/go.mod. Check the required Go version and update the builder. $_"
    } finally {
        Pop-Location
    }
    Write-Host "Verified $actual against core/server/go.mod ($GoExecutable)"
}

function Install-Generator([string]$GoExecutable, [string]$Module, [string]$Package) {
    # An @version install ignores go.sum. Keep each generator's original
    # dependency graph and use the checksums shipped with its own module.
    Push-Location -LiteralPath (Join-Path $GeneratorRoot $Module)
    try {
        Invoke-Go $GoExecutable 'install' '-mod=readonly' '-buildvcs=false' $Package
    } finally {
        Pop-Location
    }
}

function Copy-SourceTree([string]$DestinationRoot) {
    Remove-BuilderDirectory $DestinationRoot
    New-Directory (Join-Path $DestinationRoot 'core')
    Copy-Item -LiteralPath (Join-Path $RepoRoot 'core\server') -Destination (Join-Path $DestinationRoot 'core\server') -Recurse
    Copy-Item -LiteralPath (Join-Path $RepoRoot 'core\protorpc') -Destination (Join-Path $DestinationRoot 'core\protorpc') -Recurse
}

function Get-PeMachine([string]$Path) {
    $stream = [IO.File]::OpenRead($Path)
    try {
        $reader = New-Object IO.BinaryReader($stream)
        $stream.Position = 0x3c
        $peOffset = $reader.ReadInt32()
        $stream.Position = $peOffset + 4
        return $reader.ReadUInt16()
    } finally {
        $stream.Dispose()
    }
}

function Build-CoreTarget {
    param(
        [Parameter(Mandatory = $true)][string]$Name,
        [Parameter(Mandatory = $true)][string]$GoExecutable,
        [Parameter(Mandatory = $true)][string]$Architecture,
        [Parameter(Mandatory = $true)][string]$Tags,
        [Parameter(Mandatory = $true)][UInt16]$ExpectedMachine,
        [Parameter(Mandatory = $true)][string]$ServerDirectory
    )

    Write-Step "Building $Name"
    Set-GoEnvironment -GoExecutable $GoExecutable -CacheSuffix $Name
    $env:GOOS = 'windows'
    $env:GOARCH = $Architecture

    Push-Location $ServerDirectory
    try {
        $singVersion = (Invoke-Go $GoExecutable 'list' '-mod=mod' '-m' '-f' '{{.Version}}' 'github.com/sagernet/sing-box' | Out-String).Trim()
        if ([string]::IsNullOrWhiteSpace($singVersion)) {
            throw "Could not determine the sing-box version for $Name."
        }
        $destination = Join-Path $OutputDirectory $Name
        New-Directory $destination
        $output = Join-Path $destination 'ThroneCore.exe'
        $ldflags = "-w -s -X github.com/sagernet/sing-box/constant.Version=$singVersion -X ThroneCore/internal/buildidentity.SourceCommit=$sourceCommit -X ThroneCore/internal/buildidentity.SourceModified=$sourceModified -X internal/godebug.defaultGODEBUG=multipathtcp=0 -checklinkname=0"
        Invoke-Go $GoExecutable 'build' "-p=$Parallelism" '-mod=mod' '-o' $output '-trimpath' '-buildvcs=false' '-ldflags' $ldflags '-tags' $Tags '.'
    } finally {
        Pop-Location
    }

    # Read the actual embedded identity from every target before packaging.
    # -build-info exits before RPC, DNS, TUN and parent-process monitoring.
    $binaryIdentity = (Invoke-Native $output '-build-info' | Out-String)
    $expectedIdentity = "CORE_BUILD_IDENTITY commit=$sourceCommit modified=$sourceModified"
    if (-not (($binaryIdentity -split '\r?\n') -contains $expectedIdentity)) {
        throw "Built $Name did not report the selected source identity: $expectedIdentity"
    }
    $machine = Get-PeMachine $output
    if ($machine -ne $ExpectedMachine) {
        throw ('Unexpected PE machine for {0}: expected 0x{1:X4}, received 0x{2:X4}' -f $Name, $ExpectedMachine, $machine)
    }
    Write-Host "Created $output"
}

if ($env:OS -ne 'Windows_NT') {
    throw 'This one-click builder must run on Windows.'
}
if ($PSVersionTable.PSVersion.Major -lt 5) {
    throw 'PowerShell 5.1 or newer is required.'
}
if ($null -eq (Get-Command git.exe -ErrorAction SilentlyContinue)) {
    throw 'Git for Windows is required and must be available in PATH.'
}
foreach ($module in @('protobuf', 'protorpc')) {
    foreach ($file in @('go.mod', 'go.sum')) {
        $manifest = Join-Path $GeneratorRoot "$module\$file"
        if (-not (Test-Path -LiteralPath $manifest -PathType Leaf)) {
            throw "Missing $manifest. Extract the entire builder package including tools\generators."
        }
    }
}
if (-not [string]::IsNullOrWhiteSpace($env:THRONE_GO_PROXY)) {
    $env:GOPROXY = $env:THRONE_GO_PROXY
} elseif ([string]::IsNullOrWhiteSpace($env:GOPROXY)) {
    $env:GOPROXY = 'https://proxy.golang.org,direct'
    $script:AllowGoProxyFallback = $true
}
$localProxy = Join-Path $PSScriptRoot 'go-proxy'
if (Test-Path -LiteralPath $localProxy -PathType Container) {
    # Leave module authentication to Go. Only a missing file falls through
    # to the configured proxy, including on the alternate-proxy retry.
    $uri = [Uri]::new($localProxy, [UriKind]::Absolute)
    $script:GoProxyPrefix = $uri.AbsoluteUri.Replace(',', '%2C') + ','
    $env:GOPROXY = $script:GoProxyPrefix + $env:GOPROXY
    Write-Host "Using bundled Go modules first: $localProxy"
}

Write-Host 'ThroneCore one-click three-target builder' -ForegroundColor Green
Write-Host "Repository: $RepoRoot"
Write-Host "Builder cache: $BuildRoot"
Write-Host "Output: $OutputDirectory"
Write-Host "Parallelism: $Parallelism"

if ($ValidateOnly) {
    Write-Host 'Builder validation passed. No downloads or builds were performed.' -ForegroundColor Green
    exit 0
}

New-Directory $BuildRoot
$driveRoot = [IO.Path]::GetPathRoot($BuildRoot)
$drive = New-Object IO.DriveInfo($driveRoot)
$minimumFree = 5GB
if ($drive.AvailableFreeSpace -lt $minimumFree) {
    $freeGb = [Math]::Round($drive.AvailableFreeSpace / 1GB, 2)
    throw "At least 5 GB free space is required on $driveRoot (available: $freeGb GB). Set THRONE_CORE_BUILDER_ROOT to a drive with more space and run build-core.cmd again."
}

New-Directory $DownloadsDirectory
New-Directory $ToolchainsDirectory
New-Directory $ToolsDirectory
New-Directory $OutputDirectory

$sourceRepository = 'https://github.com/iransearch/Throne-G.git'
$sourceBranch = 'update/fc668b60-core-only-1.3.0-beta.1'
Write-Step 'Downloading the latest custom Core source'
Write-Host "Source repository: $sourceRepository"
Write-Host "Source branch: $sourceBranch"
# Use a fresh checkout for each run. Never pull/reset the user's local project
# or fall back to old source if the network request fails.
$sourceParent = Join-Path $RepoRoot '.core-builder\source-checkouts'
New-Directory $sourceParent
$downloadedSource = Join-Path $sourceParent ([Guid]::NewGuid().ToString('N'))
Invoke-Native 'git.exe' clone --depth 1 --single-branch --branch $sourceBranch $sourceRepository $downloadedSource
if (-not (Test-Path -LiteralPath (Join-Path $downloadedSource 'core\server\go.mod'))) {
    throw 'Downloaded branch does not contain core/server/go.mod. Build stopped.'
}
$RepoRoot = $downloadedSource
$StagingDirectory = Join-Path $sourceParent ((Split-Path -Leaf $downloadedSource) + '-staging')
$downloadedCommit = (& git.exe -C $RepoRoot rev-parse HEAD | Out-String).Trim()
if ($LASTEXITCODE -ne 0 -or $downloadedCommit -notmatch '^[0-9a-f]{40}$') {
    throw 'Could not identify the downloaded Core commit. Build stopped.'
}
Write-Host "Core commit selected for this build: $downloadedCommit" -ForegroundColor Cyan

$modernArchive = Join-Path $DownloadsDirectory "go$ModernGoVersion.windows-amd64.zip"
$legacyArchive = Join-Path $DownloadsDirectory "go-legacy-win7-$LegacyGoVersion.windows-amd64.zip"
$protocArchive = Join-Path $DownloadsDirectory "protoc-$ProtocVersion-win64.zip"
$modernDirectory = Join-Path $ToolchainsDirectory "go-modern-$ModernGoVersion"
$legacyDirectory = Join-Path $ToolchainsDirectory "go-legacy-$LegacyGoVersion"
$protocDirectory = Join-Path $ToolsDirectory "protoc-$ProtocVersion"

Write-Step 'Preparing pinned build toolchains'
Download-File "https://go.dev/dl/go$ModernGoVersion.windows-amd64.zip" $modernArchive $ModernGoSha256
if (-not $ModernOnly) {
    Download-File "https://github.com/thongtech/go-legacy-win7/releases/download/v$LegacyGoVersion/go-legacy-win7-$LegacyGoVersion.windows_amd64.zip" $legacyArchive $LegacyGoSha256
}
Download-File "https://github.com/protocolbuffers/protobuf/releases/download/v$ProtocVersion/protoc-$ProtocVersion-win64.zip" $protocArchive

if (-not (Test-Path -LiteralPath (Join-Path $modernDirectory 'go\bin\go.exe'))) {
    Expand-ZipFresh $modernArchive $modernDirectory
}
$legacyReady = $null
if (Test-Path -LiteralPath $legacyDirectory) {
    $legacyReady = Get-ChildItem -LiteralPath $legacyDirectory -Recurse -Filter go.exe -File -ErrorAction SilentlyContinue |
        Where-Object { $_.FullName -match '\\bin\\go\.exe$' } |
        Select-Object -First 1
}
if (-not $ModernOnly -and $null -eq $legacyReady) {
    Expand-ZipFresh $legacyArchive $legacyDirectory
}
if (-not (Test-Path -LiteralPath (Join-Path $protocDirectory 'bin\protoc.exe'))) {
    Expand-ZipFresh $protocArchive $protocDirectory
}

$modernGo = Find-GoExecutable $modernDirectory
if (-not $ModernOnly) { $legacyGo = Find-GoExecutable $legacyDirectory }
$protoc = Join-Path $protocDirectory 'bin\protoc.exe'
Assert-CoreToolchain $modernGo $ModernGoVersion
if (-not $ModernOnly) { Assert-CoreToolchain $legacyGo ($LegacyGoVersion.Split('-')[0]) }
Invoke-Native $protoc --version

Write-Step 'Installing pinned protobuf generators'
Set-GoEnvironment -GoExecutable $modernGo -CacheSuffix 'host-tools'
Install-Generator $modernGo 'protobuf' 'google.golang.org/protobuf/cmd/protoc-gen-go'
Install-Generator $modernGo 'protorpc' 'github.com/chai2010/protorpc/protoc-gen-protorpc'

Write-Step 'Preparing an isolated source copy'
$sourceCommit = (& git.exe -C $RepoRoot rev-parse HEAD 2>$null | Out-String).Trim()
if ($LASTEXITCODE -ne 0 -or $sourceCommit -notmatch '^[0-9a-f]{40}$' -or $sourceCommit -ne $downloadedCommit) {
    throw 'The selected Core source commit changed or could not be verified. Build stopped.'
}
$sourceStatus = (& git.exe -C $RepoRoot status --porcelain --untracked-files=normal -- core/server core/protorpc 2>$null | Out-String).Trim()
if ($LASTEXITCODE -ne 0) {
    throw 'Could not determine whether the selected Core source is modified. Build stopped.'
}
$dirty = -not [string]::IsNullOrWhiteSpace($sourceStatus)
$sourceModified = $dirty.ToString().ToLowerInvariant()
if (-not (Test-Path -LiteralPath (Join-Path $RepoRoot 'core\server\internal\buildidentity\identity.go'))) {
    throw 'Selected Core source does not support explicit source identity. Update the Core source branch.'
}
Write-Host "Embedding Core source identity: commit=$sourceCommit modified=$sourceModified" -ForegroundColor Cyan
Copy-SourceTree $StagingDirectory
$serverDirectory = Join-Path $StagingDirectory 'core\server'
$genDirectory = Join-Path $serverDirectory 'gen'
Set-GoEnvironment -GoExecutable $modernGo -CacheSuffix 'host-tools'
$goPlugin = '--plugin=protoc-gen-go=' + (Join-Path $env:GOBIN 'protoc-gen-go.exe')
$rpcPlugin = '--plugin=protoc-gen-protorpc=' + (Join-Path $env:GOBIN 'protoc-gen-protorpc.exe')
Push-Location $genDirectory
try {
    Invoke-Native $protoc $goPlugin $rpcPlugin -I . --go_out=. --protorpc_out=. libcore.proto
    # Custom Core branches carry a second schema. Regenerate it in the staged
    # source so an older local .pb.go cannot hide newly added fields.
    if (Test-Path -LiteralPath 'xray_hysteria2.proto') {
        Write-Step 'Generating Xray Hysteria2 protobuf'
        Invoke-Native $protoc $goPlugin -I . --go_out=. xray_hysteria2.proto
    }
} finally {
    Pop-Location
}

Build-CoreTarget 'windows-amd64' $modernGo 'amd64' "$BaseTags,with_purego,with_naive_outbound" 0x8664 $serverDirectory
if (-not $ModernOnly) {
    Build-CoreTarget 'windowslegacy-amd64' $legacyGo 'amd64' $BaseTags 0x8664 $serverDirectory
    Build-CoreTarget 'windowslegacy-386' $legacyGo '386' $BaseTags 0x014c $serverDirectory
}

Write-Step 'Downloading the modern Core runtime companion'
$cronet = Join-Path $OutputDirectory 'windows-amd64\libcronet.dll'
Set-GoEnvironment -GoExecutable $modernGo -CacheSuffix 'host-tools'
Push-Location $serverDirectory
try {
    $cronetModule = 'github.com/sagernet/cronet-go/lib/windows_amd64'
    Invoke-Go $modernGo mod download $cronetModule
    $cronetDirectory = (Invoke-Go $modernGo list -mod=mod -m -f '{{.Dir}}' $cronetModule | Out-String).Trim()
    $cronetSource = Join-Path $cronetDirectory 'libcronet.dll'
    if (-not (Test-Path -LiteralPath $cronetSource)) {
        throw "Matching Cronet DLL was not found: $cronetSource"
    }
    Copy-Item -LiteralPath $cronetSource -Destination $cronet -Force
} finally {
    Pop-Location
}

Write-Step 'Writing checksums and build information'
$checksumLines = New-Object Collections.Generic.List[string]
$infoLines = New-Object Collections.Generic.List[string]
$infoLines.Add("Source commit: $sourceCommit")
$infoLines.Add("Source repository: $sourceRepository")
$infoLines.Add("Source branch: $sourceBranch")
$infoLines.Add("Source checkout: $RepoRoot")
$infoLines.Add("Source dirty: $dirty")
$infoLines.Add("Built at UTC: $([DateTime]::UtcNow.ToString('o'))")
$infoLines.Add("Modern Go: $ModernGoVersion")
if (-not $ModernOnly) { $infoLines.Add("Windows 7 Go: $LegacyGoVersion") }
$infoLines.Add('Dependencies: official source go.mod/go.sum (no builder overrides)')

foreach ($file in Get-ChildItem -LiteralPath $OutputDirectory -Recurse -File | Sort-Object FullName) {
    if ($file.Name -in @('SHA256SUMS.txt', 'BUILD-INFO.txt')) {
        continue
    }
    $relative = $file.FullName.Substring($OutputDirectory.Length).TrimStart('\').Replace('\', '/')
    $checksumLines.Add("$(Get-Sha256 $file.FullName)  $relative")
}
[IO.File]::WriteAllLines((Join-Path $OutputDirectory 'SHA256SUMS.txt'), $checksumLines, [Text.Encoding]::ASCII)
[IO.File]::WriteAllLines((Join-Path $OutputDirectory 'BUILD-INFO.txt'), $infoLines, [Text.Encoding]::UTF8)

if ($ModernOnly) {
    Write-Host "`nModern x64 Core build completed successfully." -ForegroundColor Green
} else {
    Write-Host "`nAll three Core builds completed successfully." -ForegroundColor Green
}
Write-Host "Output directory: $OutputDirectory" -ForegroundColor Green
Get-ChildItem -LiteralPath $OutputDirectory -Recurse -File |
    Select-Object FullName, Length |
    Format-Table -AutoSize
Write-Host "Built from commit: $sourceCommit" -ForegroundColor Cyan
Write-Host "Core source has uncommitted changes: $dirty" -ForegroundColor Cyan
