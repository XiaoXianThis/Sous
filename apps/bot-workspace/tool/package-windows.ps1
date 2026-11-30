<#
.SYNOPSIS
  Package the bot-workspace Windows desktop release into an Inno Setup 6 .exe installer.

.DESCRIPTION
  Downloads the pinned OMP release asset from the upstream GitHub release declared in
  omp.lock, verifies its SHA-256 against the repository-pinned hash, builds the Flutter
  Windows release with the native host `flutter.bat` (no WSL/MSYS/bash subsystem), stages
  OMP plus the required app-local MSVC runtime into the package directory, and compiles a
  self-contained installer with Inno Setup 6. Nothing is read from PATH for OMP: there is
  no fallback to a locally installed `omp`. The resulting installer works on a clean
  Windows device without Dart, Bun, Flutter, Git or a machine-wide VC++ redist.

  OMP is launched by the app at <exe-dir>\runtime\omp.exe with `--mode=rpc-ui` over stdio, using the user's native approval configuration (per RuntimeLead's verified host contract). Plain `--mode rpc` is only for UI-less smoke checks, not the product entrypoint.

  LOCAL TEST PACKAGE (default): unsigned installer for local testing only; do not ship it.
  PRODUCTION PACKAGE (-Distribution): the main Flutter exe is signed from a staging copy;
  Inno Setup signs Setup, its temporary self-copies and the uninstaller natively, so
  post-build signing cannot leave those unsigned. The pinned OMP binary and the app-local
  MSVC DLLs keep their inherited signatures and are never re-signed by this script.

.PARAMETER OutFile
  Installer destination (.exe file, or a directory that may not exist yet). Defaults to $env:WOK_OUT, then build/package/bot-workspace-<version>-setup.exe.

.PARAMETER Arch
  Target architecture, x64 (default) or arm64. Selects the locked upstream asset.

.PARAMETER ReleaseDir
  Flutter Windows Release directory to package. Defaults to build\windows\<arch>\runner\Release.

.PARAMETER FlutterBat
  Native Flutter command. Defaults to flutter.bat (resolved as a Windows application).

.PARAMETER InnoSetup
  Path to Inno Setup 6 ISCC.exe. Auto-detected from common install locations when omitted.

.PARAMETER AppVersion
  Installer version. Defaults to the version in pubspec.yaml.

.PARAMETER Distribution
  Opt-in switch for the production channel. Any production input without it is rejected;
  -CertificateThumbprint and -TimestampUrl are mandatory when it is present.

.PARAMETER CertificateThumbprint
  40 hex digit SHA-1 thumbprint of an eligible code-signing certificate in the current
  user's Cert:\CurrentUser\My store. Only public certificate metadata is inspected; the
  signing key stays with its Windows provider.

.PARAMETER TimestampUrl
  Explicit HTTPS URL of a trusted RFC 3161 time stamp server. No default is supplied.

.PARAMETER SignTool
  Optional path to Windows SDK signtool.exe. When omitted, the newest SDK under
  Windows Kits\10\bin is discovered. Production signing requires a real Windows SDK SignTool.

.PARAMETER SkipFlutterBuild
  Package an existing ReleaseDir instead of running the Flutter build.

.PARAMETER Help
  Print this help and exit.

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File tool/package-windows.ps1 -OutFile "$env:WOK_OUT"

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File tool/package-windows.ps1 -Distribution -CertificateThumbprint <40-hex-thumbprint> -TimestampUrl <https-rfc3161-url> -OutFile <setup.exe>
#>
[CmdletBinding()]
param(
    [string]$OutFile = $env:WOK_OUT,
    [ValidateSet('x64', 'arm64')][string]$Arch = 'x64',
    [string]$ReleaseDir,
    [string]$FlutterBat = 'flutter.bat',
    [string]$InnoSetup,
    [string]$AppVersion,
    [string]$AppName = 'bot_workspace',
    [switch]$Distribution,
    [string]$CertificateThumbprint,
    [string]$TimestampUrl,
    [string]$SignTool,
    [switch]$SkipFlutterBuild,
    [switch]$Help
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

function Show-Help {
    @'
packaging entrypoint: apps/bot-workspace/tool/package-windows.ps1

minimal invocation (hosted agent or local Windows):
  powershell -NoProfile -ExecutionPolicy Bypass -File tool/package-windows.ps1 -OutFile "$env:WOK_OUT"
  (when WOK_OUT is set, -OutFile may be omitted)

local vs distribution artifact (printed again in the completion summary):
  LOCAL TEST PACKAGE (default): unsigned Windows installer, for local testing on the
    build machine only. Do not ship it.
  PRODUCTION PACKAGE: opt in with -Distribution, -CertificateThumbprint (40 hex digits
    of an eligible CurrentUser\My code-signing certificate) and -TimestampUrl (an HTTPS
    RFC 3161 server); -SignTool may point at a Windows SDK signtool.exe. The main Flutter
    exe is signed from a staging copy, Inno Setup natively signs Setup, its temporary
    self-copies and the uninstaller, and every artifact is verified with /pa /all /tw
    before the installer is exposed. OMP and the bundled MSVC runtime keep their
    upstream signatures.

requirements on the build host:
  Windows, Flutter SDK (flutter.bat), Visual Studio 2022 VC++ redist files, Inno Setup 6.
  Production additionally needs Windows SDK SignTool, a code-signing certificate in
  Cert:\CurrentUser\My and a trusted HTTPS RFC 3161 timestamp server.
  OMP is always downloaded from the pinned upstream release and hash-verified, never
  taken from PATH or a local install.
'@
}

if ($Help) { Show-Help; return }
# --- Production signing (explicit opt-in; fail closed) ----------------------
# -Distribution is the only switch that enables signing. Supplying any production
# input without it, or omitting a mandatory input with it, is an error before any
# download, Flutter build or compiler run.
$productionInputs = @()
if (-not [string]::IsNullOrWhiteSpace($CertificateThumbprint)) { $productionInputs += '-CertificateThumbprint' }
if (-not [string]::IsNullOrWhiteSpace($TimestampUrl)) { $productionInputs += '-TimestampUrl' }
if (-not [string]::IsNullOrWhiteSpace($SignTool)) { $productionInputs += '-SignTool' }
if ($productionInputs.Count -gt 0 -and -not $Distribution) {
    throw ("Production signing inputs supplied without -Distribution ({0}); refusing to build a production artifact." -f ($productionInputs -join ', '))
}

function Resolve-SignToolPath {
    param([string]$Requested)
    if (-not [string]::IsNullOrWhiteSpace($Requested)) {
        if (-not (Test-Path -LiteralPath $Requested -PathType Leaf)) { throw "-SignTool was not found: $Requested" }
        $item = Get-Item -LiteralPath $Requested
        if ($item.Name -ine 'signtool.exe') { throw "-SignTool must point to a Windows SDK signtool.exe: $Requested" }
        return $item.FullName
    }
    $roots = @()
    foreach ($pf in @(${env:ProgramFiles(x86)}, $env:ProgramFiles)) {
        if (-not [string]::IsNullOrWhiteSpace($pf)) {
            $binRoot = Join-Path $pf 'Windows Kits\10\bin'
            if (Test-Path -LiteralPath $binRoot) { $roots += $binRoot }
        }
    }
    if ($roots.Count -eq 0) { throw 'Windows SDK signtool.exe not found under Windows Kits\10\bin; install the Windows SDK or pass -SignTool with its absolute path.' }
    $folders = if ($Arch -eq 'arm64') { @('arm64', 'x64', 'x86') } else { @('x64', 'x86') }
    foreach ($root in $roots) {
        $versions = @(Get-ChildItem -LiteralPath $root -Directory -ErrorAction SilentlyContinue | Sort-Object -Property Name -Descending)
        foreach ($version in $versions) {
            foreach ($folder in $folders) {
                $candidate = Join-Path (Join-Path $version.FullName $folder) 'signtool.exe'
                if (Test-Path -LiteralPath $candidate -PathType Leaf) { return (Get-Item -LiteralPath $candidate).FullName }
            }
        }
    }
    throw 'No Windows SDK signtool.exe found under Windows Kits\10\bin; install the Windows SDK or pass -SignTool with its absolute path.'
}

$script:ProductionSignToolPath = $null
$script:ProductionThumbprint = $null
$script:ProductionTimestampUrl = $null

function Assert-SignedArtifact {
    param([string]$Path, [string]$Label)
    # /pa verifies the chain to a trusted root and revocation; /all covers every
    # signature; /tw turns a missing timestamp into a nonzero exit code. Any nonzero
    # exit (including warnings, code 2) is a failure. This is real chain/issuer
    # verification, not just a thumbprint comparison.
    $verifyArgs = @('verify', '/pa', '/all', '/tw', $Path)
    & $script:ProductionSignToolPath @verifyArgs
    $verifyExit = $LASTEXITCODE
    if ($verifyExit -ne 0) {
        throw ("{0}: signtool verify /pa /all /tw failed (exit {1}); refusing to promote an unverified artifact." -f $Label, $verifyExit)
    }
    $signature = Get-AuthenticodeSignature -LiteralPath $Path
    if ($signature.Status -ne 'Valid') {
        throw ("{0}: Authenticode status is '{1}' ({2})." -f $Label, $signature.Status, $signature.StatusMessage)
    }
    if ($null -eq $signature.SignerCertificate) { throw ("{0}: no signer certificate found." -f $Label) }
    $actual = ([string]$signature.SignerCertificate.Thumbprint).ToUpperInvariant()
    if ($actual -ne $script:ProductionThumbprint) {
        throw ("{0}: signer thumbprint {1} does not match the requested {2}." -f $Label, $actual, $script:ProductionThumbprint)
    }
    if ([string]::IsNullOrWhiteSpace($signature.SignerCertificate.Issuer)) { throw ("{0}: signer certificate has no issuer." -f $Label) }
    if ($null -eq $signature.TimeStamperCertificate) { throw ("{0}: no RFC 3161 timestamp token found." -f $Label) }
}

function Invoke-ProductionSign {
    param([string]$Path)
    # /s My + /sha1 selects exactly the validated certificate; no /f, /p, /csp, /kc,
    # /a or /n: the private key stays with its provider and no ambiguous auto-select.
    & $script:ProductionSignToolPath sign /s My /sha1 $script:ProductionThumbprint /fd sha256 /tr $script:ProductionTimestampUrl /td sha256 $Path
    if ($LASTEXITCODE -ne 0) { throw "signtool sign failed for $Path (exit $LASTEXITCODE)." }
    Assert-SignedArtifact -Path $Path -Label $Path
}

if ($Distribution) {
    if ([string]::IsNullOrWhiteSpace($CertificateThumbprint)) { throw '-Distribution requires -CertificateThumbprint (40 hex digits from Cert:\CurrentUser\My).' }
    if ([string]::IsNullOrWhiteSpace($TimestampUrl)) { throw '-Distribution requires -TimestampUrl (an explicit HTTPS RFC 3161 server); no timestamp URL is defaulted.' }

    $script:ProductionThumbprint = ($CertificateThumbprint -replace '\s', '').ToUpperInvariant()
    if ($script:ProductionThumbprint -notmatch '^[0-9A-F]{40}$') {
        throw '-CertificateThumbprint must be 40 hex digits.'
    }

    $parsedUri = $null
    if (-not [System.Uri]::TryCreate($TimestampUrl, [System.UriKind]::Absolute, [ref]$parsedUri) -or
        $parsedUri.Scheme -ine 'https' -or [string]::IsNullOrWhiteSpace($parsedUri.Host) -or
        $parsedUri.UserInfo -or $parsedUri.Query -or $parsedUri.Fragment) {
        throw '-TimestampUrl must be an HTTPS RFC 3161 endpoint without credentials, query or fragment.'
    }
    $script:ProductionTimestampUrl = $parsedUri.AbsoluteUri

    $certPath = 'Cert:\CurrentUser\My\' + $script:ProductionThumbprint
    if (-not (Test-Path -LiteralPath $certPath)) {
        throw 'Requested code-signing certificate not found in Cert:\CurrentUser\My.'
    }
    $cert = Get-Item -LiteralPath $certPath
    $eku = @($cert.EnhancedKeyUsageList | ForEach-Object { $_.ObjectId })
    $now = Get-Date
    if ($eku -notcontains '1.3.6.1.5.5.7.3.3' -or $cert.NotBefore -gt $now -or $cert.NotAfter -le $now -or -not $cert.HasPrivateKey) {
        throw 'Requested certificate requires the code-signing EKU, current validity and an associated signing key.'
    }
    $script:ProductionSignToolPath = Resolve-SignToolPath -Requested $SignTool
    Write-Host 'Production signing enabled with the selected Windows certificate and RFC 3161 timestamp server.'
}

$projectRoot = Split-Path -Parent $PSScriptRoot
$LockFile = Join-Path $PSScriptRoot 'omp.lock'
if (-not (Test-Path -LiteralPath $LockFile)) { throw "OMP lock file not found: $LockFile" }

function Read-Lock {
    param([string]$Path)
    $map = @{}
    foreach ($line in [System.IO.File]::ReadAllLines($Path)) {
        if ([string]::IsNullOrWhiteSpace($line) -or $line.TrimStart().StartsWith('#')) { continue }
        $pos = $line.IndexOf('=')
        if ($pos -lt 1) { throw "Malformed lock line: $line" }
        $map[$line.Substring(0, $pos).Trim()] = $line.Substring($pos + 1).Trim()
    }
    return $map
}
$lock = Read-Lock -Path $LockFile
function Get-LockValue {
    param([string]$Key)
    if (-not $lock.ContainsKey($Key)) { throw "Missing lock key: $Key" }
    return [string]$lock[$Key]
}
foreach ($key in @('OMP_VERSION','OMP_RELEASE_URL','OMP_LICENSE','OMP_ENTRYPOINT','OMP_LICENSE_ASSET','OMP_SHA256_LICENSE','OMP_ASSET_WINDOWS_X64','OMP_SHA256_WINDOWS_X64','OMP_ASSET_WINDOWS_ARM64','OMP_SHA256_WINDOWS_ARM64')) {
    if (-not $lock.ContainsKey($key) -or [string]::IsNullOrWhiteSpace($lock[$key])) { throw "Missing or empty lock key: $key" }
    if ($key -like 'OMP_SHA256_*' -and $lock[$key] -notmatch '^[0-9a-fA-F]{64}$') { throw "Invalid sha256 in lock key: $key" }
}

if ([string]::IsNullOrWhiteSpace($AppVersion)) {
    $pubspec = Join-Path $projectRoot 'pubspec.yaml'
    if (Test-Path -LiteralPath $pubspec) {
        $match = Select-String -LiteralPath $pubspec -Pattern '^\s*version:\s*(\S+)' | Select-Object -First 1
        if ($match) { $AppVersion = ($match.Matches[0].Groups[1].Value -split '\+')[0] }
    }
    if ([string]::IsNullOrWhiteSpace($AppVersion)) { $AppVersion = '0.1.0' }
}

if ([string]::IsNullOrWhiteSpace($ReleaseDir)) {
    $ReleaseDir = Join-Path $projectRoot ("build\windows\{0}\runner\Release" -f $Arch)
}
$ReleaseDir = [System.IO.Path]::GetFullPath($ReleaseDir)

if ([string]::IsNullOrWhiteSpace($OutFile)) {
    $OutFile = Join-Path $projectRoot ("build\package\bot-workspace-{0}-setup.exe" -f $AppVersion)
} elseif ([System.IO.Path]::GetExtension($OutFile).ToLowerInvariant() -ne '.exe') {
    # WOK_OUT / -OutFile may be a directory that does not exist yet.
    $OutFile = Join-Path $OutFile ("bot-workspace-{0}-setup.exe" -f $AppVersion)
}
$OutFile = [System.IO.Path]::GetFullPath($OutFile)
$outDirectory = Split-Path -Parent $OutFile
if (-not (Test-Path -LiteralPath $outDirectory)) {
    New-Item -ItemType Directory -Force -Path $outDirectory | Out-Null
}

$stageRoot = Join-Path $projectRoot 'build\staging\windows'
# Keep the verified OMP/LICENSE cache across runs; only stale .part files are removed.
New-Item -ItemType Directory -Force -Path $stageRoot | Out-Null

function Save-PinnedAsset {
    param(
        [string]$Url,
        [string]$ExpectedSha256,
        [string]$Destination
    )
    $expected = $ExpectedSha256.ToLowerInvariant()
    if (Test-Path -LiteralPath $Destination) {
        $cached = (Get-FileHash -LiteralPath $Destination -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($cached -eq $expected) {
            Write-Host ("Reusing verified cache {0} sha256={1}" -f (Split-Path -Leaf $Destination), $cached)
            return
        }
        Remove-Item -LiteralPath $Destination -Force
    }
    $partial = $Destination + '.part'
    for ($attempt = 1; $attempt -le 3; $attempt++) {
        try {
            if (Test-Path -LiteralPath $partial) { Remove-Item -LiteralPath $partial -Force }
            $iwrParams = @{ Uri = $Url; OutFile = $partial; ErrorAction = 'Stop' }
            if ($PSVersionTable.PSVersion.Major -lt 6) { $iwrParams['UseBasicParsing'] = $true }
            Invoke-WebRequest @iwrParams | Out-Null
            break
        } catch {
            if ($attempt -eq 3) { throw "Failed to download $Url after 3 attempts: $($_.Exception.Message)" }
            Start-Sleep -Seconds 2
        }
    }
    $actual = (Get-FileHash -LiteralPath $partial -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $expected) {
        Remove-Item -LiteralPath $partial -Force
        throw "SHA-256 mismatch for $Url (expected $expected, got $actual). Refusing to package an unverified runtime."
    }
    Move-Item -LiteralPath $partial -Destination $Destination -Force
    Write-Host ("Verified {0} sha256={1}" -f (Split-Path -Leaf $Destination), $actual)
}

$releaseUrl = Get-LockValue 'OMP_RELEASE_URL'
$version = Get-LockValue 'OMP_VERSION'
$assetKey = if ($Arch -eq 'arm64') { 'OMP_ASSET_WINDOWS_ARM64' } else { 'OMP_ASSET_WINDOWS_X64' }
$hashKey = if ($Arch -eq 'arm64') { 'OMP_SHA256_WINDOWS_ARM64' } else { 'OMP_SHA256_WINDOWS_X64' }
$ompAsset = Get-LockValue $assetKey
$ompHash = Get-LockValue $hashKey
$licenseAsset = Get-LockValue 'OMP_LICENSE_ASSET'
$licenseHash = Get-LockValue 'OMP_SHA256_LICENSE'

$stagedOmp = Join-Path $stageRoot 'omp.exe'
$stagedLicense = Join-Path $stageRoot 'LICENSE'
Write-Host "Fetching pinned OMP $version ($Arch) for Windows."
Save-PinnedAsset -Url "$releaseUrl/$ompAsset" -ExpectedSha256 $ompHash -Destination $stagedOmp
Save-PinnedAsset -Url "$releaseUrl/$licenseAsset" -ExpectedSha256 $licenseHash -Destination $stagedLicense

if (-not $SkipFlutterBuild) {
    if ($Arch -eq 'arm64' -and $env:PROCESSOR_ARCHITECTURE -ne 'ARM64') {
        throw 'arm64 packaging requires a native Windows arm64 host: flutter build windows does not expose --target-platform on this SDK.'
    }
    $flutterCommand = Get-Command -Name $FlutterBat -CommandType Application -ErrorAction SilentlyContinue
    if (-not $flutterCommand) {
        throw "Native Flutter command '$FlutterBat' not found. Install the Flutter SDK and ensure flutter.bat is available on PATH, or pass -FlutterBat with its absolute path."
    }
    Write-Host "Resolving locked dependencies with native host: $($flutterCommand.Source)"
    Push-Location $projectRoot
    try {
        & $flutterCommand.Source pub get --enforce-lockfile
        if ($LASTEXITCODE -ne 0) { throw "flutter.bat pub get --enforce-lockfile failed with exit code $LASTEXITCODE; refresh pubspec.lock deliberately before packaging" }
    } finally {
        Pop-Location
    }
    Write-Host "Building Flutter Windows release with native host: $($flutterCommand.Source)"
    Push-Location $projectRoot
    try {
        & $flutterCommand.Source build windows --release --no-pub
        if ($LASTEXITCODE -ne 0) { throw "flutter.bat build windows --release --no-pub failed with exit code $LASTEXITCODE" }
    } finally {
        Pop-Location
    }
}

if (-not (Test-Path -LiteralPath $ReleaseDir)) { throw "Flutter release directory not found: $ReleaseDir" }
$mainExe = Join-Path $ReleaseDir ($AppName + '.exe')
if (-not (Test-Path -LiteralPath $mainExe)) { throw "Expected Flutter executable not found: $mainExe" }
$packageDir = $ReleaseDir
if ($Distribution) {
    # Sign a staging copy so the local default ReleaseDir never picks up a signed
    # main exe (a later test or -SkipFlutterBuild run stays unsigned and untouched).
    $packageDir = Join-Path $stageRoot ("package\{0}" -f $Arch)
    if (Test-Path -LiteralPath $packageDir) { Remove-Item -LiteralPath $packageDir -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $packageDir | Out-Null
    Get-ChildItem -LiteralPath $ReleaseDir -Force | Copy-Item -Destination $packageDir -Recurse -Force
}

# The Flutter runner is a native C++ app and needs the MSVC runtime. Bundle it
# app-locally instead of assuming a machine-wide VC++ redistributable exists.
# Visual Studio is discovered with vswhere (edition-independent); no hard-coded
# edition path and no substituting DLLs from the system directory.
function Copy-AppLocalMsvcRuntime {
    param([string]$TargetDir, [string]$TargetArch)

    $vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio\Installer\vswhere.exe'
    if (-not (Test-Path -LiteralPath $vswhere)) {
        throw "vswhere.exe not found at $vswhere. Install the Visual Studio 2022 installer tools before packaging."
    }
    $component = if ($TargetArch -eq 'arm64') {
        'Microsoft.VisualStudio.Component.VC.Tools.ARM64'
    } else {
        'Microsoft.VisualStudio.Component.VC.Tools.x86.x64'
    }
    $installations = & $vswhere -products * -requires $component -property installationPath
    if ($LASTEXITCODE -ne 0) { throw "vswhere failed with exit code $LASTEXITCODE" }
    $installations = @($installations | Where-Object { -not [string]::IsNullOrWhiteSpace($_) } | ForEach-Object { $_.Trim() })
    if ($installations.Count -eq 0) {
        throw "No Visual Studio installation with $component found via vswhere; cannot stage the app-local MSVC runtime."
    }

    $archFolder = if ($TargetArch -eq 'arm64') { 'arm64' } else { 'x64' }
    $required = @('msvcp140.dll', 'vcruntime140.dll', 'vcruntime140_1.dll')
    $chosen = $null
    foreach ($installation in $installations) {
        $redistBase = Join-Path $installation 'VC\Redist\MSVC'
        if (-not (Test-Path -LiteralPath $redistBase)) { continue }
        $versions = Get-ChildItem -LiteralPath $redistBase -Directory -ErrorAction SilentlyContinue |
            Sort-Object -Property Name -Descending
        foreach ($v in $versions) {
            $crt = Join-Path $v.FullName (Join-Path $archFolder 'Microsoft.VC143.CRT')
            if (-not (Test-Path -LiteralPath $crt)) { continue }
            $missing = @($required | Where-Object { -not (Test-Path -LiteralPath (Join-Path $crt $_)) })
            if ($missing.Count -eq 0) { $chosen = $crt; break }
        }
        if ($chosen) { break }
    }
    if (-not $chosen) {
        throw ("App-local MSVC runtime ({0}\Microsoft.VC143.CRT with {1}) not found under any vswhere installation. " -f $archFolder, ($required -join ', ')) +
              "Install the VC++ tools and redistributable files for $TargetArch in Visual Studio 2022 before packaging."
    }
    Get-ChildItem -LiteralPath $chosen -Filter '*.dll' -File | ForEach-Object {
        Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $TargetDir $_.Name) -Force
    }
    Write-Host "Staged app-local MSVC runtime from $chosen"
}

$runtimeDir = Join-Path $packageDir 'runtime'
if (-not (Test-Path -LiteralPath $runtimeDir)) { New-Item -ItemType Directory -Force -Path $runtimeDir | Out-Null }
Copy-Item -LiteralPath $stagedOmp -Destination (Join-Path $runtimeDir 'omp.exe') -Force
Copy-Item -LiteralPath $stagedLicense -Destination (Join-Path $runtimeDir 'LICENSE') -Force
[System.IO.File]::WriteAllText(
    (Join-Path $runtimeDir 'OMP_VERSION.txt'),
    ("OMP {0} ({1}) - {2}, entrypoint: {3}`n" -f $version, $Arch, (Get-LockValue 'OMP_LICENSE'), (Get-LockValue 'OMP_ENTRYPOINT')),
    (New-Object System.Text.UTF8Encoding($false))
)
Copy-AppLocalMsvcRuntime -TargetDir $packageDir -TargetArch $Arch

if ($Distribution) {
    # Only the Flutter main executable is signed here; the pinned OMP binary and
    # app-local MSVC DLLs keep their inherited signatures (no re-signing upstream).
    $packagedMainExe = Join-Path $packageDir ($AppName + '.exe')
    Invoke-ProductionSign -Path $packagedMainExe
}

if ([string]::IsNullOrWhiteSpace($InnoSetup)) {
    $candidates = @(
        (Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'),
        (Join-Path $env:ProgramFiles 'Inno Setup 6\ISCC.exe'),
        (Join-Path $env:LOCALAPPDATA 'Programs\Inno Setup 6\ISCC.exe')
    )
    $found = $candidates | Where-Object { $_ -and (Test-Path -LiteralPath $_) } | Select-Object -First 1
    if (-not $found) {
        $command = Get-Command -Name 'ISCC.exe' -CommandType Application -ErrorAction SilentlyContinue
        if ($command) { $found = $command.Source }
    }
    if (-not $found) { throw 'Inno Setup 6 ISCC.exe not found. Install Inno Setup 6 or pass -InnoSetup with its path.' }
    $InnoSetup = $found
}
# ISCC.exe /? prints "Inno Setup 6 Command-Line Compiler" and exits 1 by design.
# FileVersion/ProductVersion are 0.0.0.0 on winget builds, so parse the banner
# instead; the compiler run below is the authoritative self-check.
$bannerOut = Join-Path $stageRoot 'iscc-out.txt'
$bannerErr = Join-Path $stageRoot 'iscc-err.txt'
Start-Process -FilePath $InnoSetup -ArgumentList '/?' -NoNewWindow -Wait -RedirectStandardOutput $bannerOut -RedirectStandardError $bannerErr | Out-Null
$bannerLines = @()
foreach ($bannerFile in @($bannerOut, $bannerErr)) {
    if (Test-Path -LiteralPath $bannerFile) { $bannerLines += @(Get-Content -LiteralPath $bannerFile -TotalCount 3 -ErrorAction SilentlyContinue) }
}
if (-not ($bannerLines -match 'Inno Setup 6')) {
    throw "$InnoSetup does not identify itself as Inno Setup 6 in its /? banner; refusing to guess the compiler version."
}

$sourceDir = $packageDir.Replace('"', '""')
$baseName = [System.IO.Path]::GetFileNameWithoutExtension($OutFile)
$installerOutDir = if ($Distribution) { Join-Path $stageRoot ("dist\{0}" -f $Arch) } else { $outDirectory }
if ($Distribution) {
    New-Item -ItemType Directory -Force -Path $installerOutDir | Out-Null
}
$stagedInstaller = Join-Path $installerOutDir ($baseName + '.exe')
if ($Distribution -and (Test-Path -LiteralPath $stagedInstaller)) {
    # Never verify or promote a leftover artifact from an earlier failed run.
    Remove-Item -LiteralPath $stagedInstaller -Force
}
$outputDir = $installerOutDir.Replace('"', '""')
$innoArch = if ($Arch -eq 'arm64') { 'arm64' } else { 'x64' }
$signToolIss = if ($Distribution) { "`nSignTool=bot-workspace-production`nSignedUninstaller=yes" } else { '' }
$issPath = Join-Path $stageRoot 'bot-workspace.iss'
$iss = @"
#define MyAppName "Bot Workspace"
#define MyAppVersion "$AppVersion"
#define MyAppPublisher "dev.botworkspace"
#define MyAppExeName "$AppName.exe"

[Setup]
AppId={{49F5C0D7-93F5-4C0E-9F97-9DF75B16C4A1}
AppName={#MyAppName}
AppVersion={#MyAppVersion}
AppPublisher={#MyAppPublisher}
PrivilegesRequired=lowest$signToolIss
DefaultDirName={localappdata}\Programs\Bot Workspace
DefaultGroupName={#MyAppName}
OutputDir="$outputDir"
OutputBaseFilename="$baseName"
Compression=lzma2
SolidCompression=yes
WizardStyle=modern
ArchitecturesAllowed=$innoArch
ArchitecturesInstallIn64BitMode=$innoArch

[Tasks]
Name: "desktopicon"; Description: "Create a desktop shortcut"; GroupDescription: "Additional shortcuts:"

[Files]
Source: "$sourceDir\*"; DestDir: "{app}"; Flags: ignoreversion recursesubdirs createallsubdirs

[Icons]
Name: "{group}\{#MyAppName}"; Filename: "{app}\{#MyAppExeName}"; WorkingDir: "{app}"
Name: "{autodesktop}\{#MyAppName}"; Filename: "{app}\{#MyAppExeName}"; Tasks: desktopicon; WorkingDir: "{app}"

[Run]
Filename: "{app}\{#MyAppExeName}"; Description: "Launch {#MyAppName}"; Flags: nowait postinstall skipifsilent
"@
[System.IO.File]::WriteAllText($issPath, $iss, (New-Object System.Text.UTF8Encoding($false)))

$innoArgs = @()
if ($Distribution) {
    # Inno replaces $f with the quoted target file; $q supplies quotes for the
    # tool path and URL; $$ escapes any literal '$' in caller-supplied values.
    $toolForInno = $script:ProductionSignToolPath.Replace('$', '$$')
    $urlForInno = $script:ProductionTimestampUrl.Replace('$', '$$')
    $toolCommand = '$q{0}$q sign /s My /sha1 {1} /fd sha256 /tr $q{2}$q /td sha256 $f' -f $toolForInno, $script:ProductionThumbprint, $urlForInno
    $innoArgs += ('-sbot-workspace-production=' + $toolCommand)
}
$innoArgs += $issPath

$channelLabel = if ($Distribution) { 'production, natively signed' } else { 'local test, unsigned' }
Write-Host ("Compiling installer with Inno Setup 6 ({0}): {1}" -f $channelLabel, $InnoSetup)
& $InnoSetup @innoArgs
if ($LASTEXITCODE -ne 0) { throw "Inno Setup compilation failed with exit code $LASTEXITCODE" }
if (-not (Test-Path -LiteralPath $stagedInstaller) -or (Get-Item -LiteralPath $stagedInstaller).Length -le 0) {
    throw "Inno Setup reported success but the expected output is missing or empty: $stagedInstaller"
}

if ($Distribution) {
    Assert-SignedArtifact -Path $stagedInstaller -Label 'installer'
    # Publish on the destination volume via an atomic rename or replacement.
    $publishFile = Join-Path $outDirectory ('.botworkspace-' + [guid]::NewGuid().ToString('N') + '.exe')
    $previousFile = $publishFile + '.backup'
    try {
        [System.IO.File]::Copy($stagedInstaller, $publishFile)
        if ([System.IO.File]::Exists($OutFile)) {
            [System.IO.File]::Replace($publishFile, $OutFile, $previousFile)
        } else {
            [System.IO.File]::Move($publishFile, $OutFile)
        }
        [System.IO.File]::Delete($previousFile)
    } finally {
        [System.IO.File]::Delete($publishFile)
    }
}
if (-not (Test-Path -LiteralPath $OutFile) -or (Get-Item -LiteralPath $OutFile).Length -le 0) {
    throw "Expected final installer missing or empty: $OutFile"
}
Write-Host "OK: $OutFile"
if ($Distribution) {
    Write-Host 'Channel: PRODUCTION - verified Authenticode and RFC 3161 timestamp; Inno signing enabled for Setup, temporary self-copies and uninstaller.'
} else {
    Write-Host 'Channel: LOCAL TEST ONLY - unsigned installer. Supply -Distribution, -CertificateThumbprint and -TimestampUrl for production.'
}
Write-Host "Installed runtime: <exe-dir>\runtime\omp.exe (OMP $version, $($lock['OMP_LICENSE']), $($lock['OMP_ENTRYPOINT']))."
