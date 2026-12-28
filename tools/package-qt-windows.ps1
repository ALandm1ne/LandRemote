# Build a Windows x64 package. Never install, stop a resident, or copy pairing state.
[CmdletBinding(DefaultParameterSetName = 'Build')]
param(
    [string]$QtRoot = $env:QT_ROOT,
    [string]$MingwBin = $env:MINGW_BIN,
    [Parameter(Mandatory, ParameterSetName = 'Build')][string]$BuildDirectory,
    [Parameter(Mandatory, ParameterSetName = 'Build')][string]$PackageDirectory,
    [Parameter(Mandatory, ParameterSetName = 'Validate')][switch]$ValidateOnly,
    [switch]$Archive,
    [ValidatePattern('\Av?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?\z')]
    [string]$Version = '0.2.6',
    [ValidatePattern('\A[A-Za-z0-9._-]*\z')][string]$Commit = '',
    [ValidatePattern('\A(?:[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100})?\z')][string]$DefaultUpdateRepo = '',
    [string]$DefaultUpdateMirror = '',
    [string]$DefaultUpdatePublicKey = '',
    [string]$DefaultSignalURL = '',
    [string]$DefaultSignalCertPin = '',
    [string]$DefaultSignalTokenFile = '',
    [switch]$OfficialRelease,
    [switch]$DefaultUpdateRepoPublic
)
$ErrorActionPreference = 'Stop'
# Use the same unprefixed SemVer in CMake, Go and the installer filename.
$Version = $Version -creplace '^v', ''
if ($Version.Length -gt 127 -or $Version -cnotmatch '\A(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?\z') {
    throw 'Invalid semantic version.'
}
$prerelease = $Matches[4]
foreach ($identifier in ($prerelease -split '\.')) {
    if ($identifier -match '^0[0-9]+$') { throw 'Invalid numeric prerelease identifier.' }
}
if ($OfficialRelease) {
    if ($prerelease) { throw 'OfficialRelease does not allow prerelease versions.' }
    if ([string]::IsNullOrWhiteSpace($DefaultUpdateRepo)) { throw 'OfficialRelease requires -DefaultUpdateRepo.' }
    if ([string]::IsNullOrWhiteSpace($DefaultUpdateMirror)) { throw 'OfficialRelease requires -DefaultUpdateMirror.' }
    if ([string]::IsNullOrWhiteSpace($DefaultUpdatePublicKey)) { throw 'OfficialRelease requires -DefaultUpdatePublicKey.' }
    $DefaultUpdateRepoPublic = $true
}
$root = Split-Path $PSScriptRoot -Parent
if ($DefaultUpdateRepo.Contains('..') -or $DefaultUpdateRepo -match '(^|/)\.(/|$)') { throw 'Invalid update repository.' }
if ($DefaultUpdateMirror) {
    $mirror = $null
    if ([Text.Encoding]::UTF8.GetByteCount($DefaultUpdateMirror) -gt 512 -or
        $DefaultUpdateMirror -cnotmatch '\Ahttps://[^/\s"''?#@\\]+(?<path>/[^\s"''?#\\]+)\z' -or
        ![Uri]::TryCreate($DefaultUpdateMirror, [UriKind]::Absolute, [ref]$mirror) -or
        !$mirror.Host -or !$mirror.IsWellFormedOriginalString()) {
        throw 'Invalid update mirror URL.'
    }
    # Auto mode cannot use GitHub as its mirror. Match policyFor in update_source.go.
    if ($OfficialRelease -and $mirror.Host.TrimEnd('.') -in @('github.com', 'api.github.com')) {
        throw 'Invalid update mirror URL.'
    }
    # Check the original path before normalization hides dot segments or encoded separators.
    $mirrorPath = [Uri]::UnescapeDataString($Matches['path'])
    if ($Matches['path'] -match '%2f' -or $mirrorPath -match '[\\%]|//|(?:^|/)\.{1,2}(?:/|$)' -or
        !$mirrorPath.EndsWith('.json', [StringComparison]::Ordinal)) {
        throw 'Invalid update mirror URL.'
    }
}
if ($DefaultUpdatePublicKey) {
    foreach ($publicKey in ($DefaultUpdatePublicKey -split ',')) {
        if ($publicKey -cnotmatch '\A[A-Za-z0-9+/]{43}=\z') { throw 'Invalid update public key.' }
        $keyBytes = [Convert]::FromBase64String($publicKey)
        if ($keyBytes.Length -ne 32 -or [Convert]::ToBase64String($keyBytes) -cne $publicKey) {
            throw 'Invalid update public key.'
        }
    }
}
if (($DefaultSignalCertPin -or $DefaultSignalTokenFile) -and [string]::IsNullOrWhiteSpace($DefaultSignalURL)) {
    throw 'DefaultSignalCertPin and DefaultSignalTokenFile require -DefaultSignalURL.'
}
if ($DefaultSignalURL) {
    $sigUri = $null
    if ([Text.Encoding]::UTF8.GetByteCount($DefaultSignalURL) -gt 512 -or
        $DefaultSignalURL -cnotmatch '\Awss://[^/\s"''?#@\\]+(?:/[^\s"''?#\\]*)?\z' -or
        ![Uri]::TryCreate($DefaultSignalURL, [UriKind]::Absolute, [ref]$sigUri) -or
        $sigUri.Scheme -cne 'wss' -or !$sigUri.Host -or !$sigUri.IsWellFormedOriginalString()) {
        throw 'Invalid default signal URL.'
    }
}
if ($DefaultSignalCertPin) {
    if ($DefaultSignalCertPin -cnotmatch '\Asha256:[0-9a-fA-F]{64}\z') {
        throw 'Invalid default signal cert pin.'
    }
    $DefaultSignalCertPin = $DefaultSignalCertPin.ToLowerInvariant()
}
$defaultSignalToken = ''
if ($DefaultSignalTokenFile) {
    if (!(Test-Path -LiteralPath $DefaultSignalTokenFile -PathType Leaf)) {
        throw 'DefaultSignalTokenFile not found.'
    }
    $defaultSignalToken = [IO.File]::ReadAllText((Resolve-Path -LiteralPath $DefaultSignalTokenFile).Path, [Text.Encoding]::UTF8).Trim()
    if (!$defaultSignalToken -or $defaultSignalToken.Length -gt 4096 -or $defaultSignalToken -match '[\x00-\x1F\x7F\s"''\\`]') {
        throw 'Invalid default signal token.'
    }
}
if ($ValidateOnly) { return }
if (!$Commit -and (Get-Command git.exe -ErrorAction SilentlyContinue)) {
    try {
        $sha = & git.exe -C $root rev-parse --short HEAD 2>$null
        if ($LASTEXITCODE -eq 0 -and $sha -match '^[0-9a-f]+$') { $Commit = $sha }
    } catch { Write-Verbose 'Git revision unavailable.' }
}
if ([string]::IsNullOrWhiteSpace($QtRoot) -or !(Test-Path -LiteralPath $QtRoot -PathType Container)) {
    throw 'Provide -QtRoot or set QT_ROOT to an existing Qt SDK directory (see BUILDING.md).'
}
if ([string]::IsNullOrWhiteSpace($MingwBin) -or !(Test-Path -LiteralPath $MingwBin -PathType Container)) {
    throw 'Provide -MingwBin or set MINGW_BIN to an existing MinGW bin directory (see BUILDING.md).'
}
$qt = (Resolve-Path -LiteralPath $QtRoot).Path
$mingw = (Resolve-Path -LiteralPath $MingwBin).Path
$build = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BuildDirectory)
$stage = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($PackageDirectory)
$zip = "$stage.zip"
# Never silently mix old binaries, test peers, or state into a distributable directory.
if ($build -eq $stage -or ($build+'\').StartsWith($stage+'\',[StringComparison]::OrdinalIgnoreCase) -or ($stage+'\').StartsWith($build+'\',[StringComparison]::OrdinalIgnoreCase)) { throw 'Build and package must be separate, non-nested directories.' }
if ((Test-Path -LiteralPath $build) -or (Test-Path -LiteralPath $stage) -or ($Archive -and (Test-Path -LiteralPath $zip))) { throw 'Use new build, package and archive paths; nothing is overwritten.' }
if (!(Test-Path -LiteralPath "$mingw\g++.exe") -or !(Test-Path -LiteralPath "$qt\bin\windeployqt.exe")) { throw 'Qt/MinGW tools not found (see BUILDING.md).' }
function Invoke-Step([string]$exe, [string[]]$argv) {
    & $exe @argv
    if ($LASTEXITCODE -ne 0) { throw "$(Split-Path $exe -Leaf) failed (exit $LASTEXITCODE). Incomplete staging directory is not a package." }
}
$oldPath = $env:Path
Push-Location -LiteralPath $root
try {
    $env:Path = "$qt\bin;$mingw;$oldPath"
    $cmake = (Get-Command cmake.exe -ErrorAction Stop).Source
    Invoke-Step $cmake @('-S','desktop/qt','-B',$build,'-G','Ninja',"-DCMAKE_PREFIX_PATH=$qt",'-DCMAKE_CXX_COMPILER=g++','-DCMAKE_BUILD_TYPE=Release','-DBUILD_TESTING=OFF',"-DLANDREMOTE_VERSION=$Version","-DLANDREMOTE_COMMIT=$Commit")
    Invoke-Step $cmake @('--build',$build,'--target','landremote-qt')
    Invoke-Step $cmake @('--install',$build,'--prefix',$stage)
    Invoke-Step "$qt\bin\windeployqt.exe" @('--release','--no-translations','--compiler-runtime','--skip-plugin-types','qmltooling','--qmldir','desktop/qt/ui',"$stage\landremote-qt.exe")
    # Always build the real CGO backend from this tree. Never copy an exe from CTest or bin/.
    $link = "-X main.appVersion=$Version -X main.appCommit=$Commit -X main.defaultUpdateRepo=$DefaultUpdateRepo -X main.defaultUpdateMirror=$DefaultUpdateMirror -X main.defaultUpdatePublicKey=$DefaultUpdatePublicKey"
    if ($DefaultUpdateRepoPublic) { $link += ' -X main.updateRepoPublicCapability=true' }
    if ($DefaultSignalURL) { $link += " -X main.defaultSignalURL=$DefaultSignalURL" }
    if ($DefaultSignalCertPin) { $link += " -X main.defaultSignalCertPin=$DefaultSignalCertPin" }
    if ($defaultSignalToken) { $link += " -X main.defaultSignalToken=$defaultSignalToken" }
    Invoke-Step "$PSScriptRoot\media-go.ps1" @('build','-trimpath','-ldflags',$link,'-o',"$stage\landremote.exe",'./cmd/landremote')
    # media-go forces CGO on. Build the detached helper with the same Go and module cache,
    # without any runtime dependency on the application files Setup replaces.
    . "$PSScriptRoot\go-toolchain.ps1"
    $go = Resolve-LandRemoteGo
    $oldCgo = $env:CGO_ENABLED
    $oldGoPath = $env:GOPATH
    try {
        $env:CGO_ENABLED = '0'
        if (Test-Path -LiteralPath (Join-Path $root '.local\gopath') -PathType Container) {
            $env:GOPATH = Join-Path $root '.local\gopath'
        }
        Invoke-Step $go @('build','-trimpath','-ldflags','-H=windowsgui -s -w','-o',"$stage\landremote-update.exe",'./cmd/landremote-update')
        if ($OfficialRelease) {
            if (!(Test-Path -LiteralPath "$stage\landremote-update.exe" -PathType Leaf)) { throw 'Missing update helper.' }
            # Windows PowerShell needs a pipeline to wait for a GUI executable and capture stdout.
            $protocol = & "$stage\landremote-update.exe" --protocol-version | Out-String
            if ($LASTEXITCODE -ne 0 -or $protocol.Trim() -cne '2') {
                throw 'OfficialRelease requires update helper protocol v2.'
            }
        }
    } finally {
        $env:CGO_ENABLED = $oldCgo
        $env:GOPATH = $oldGoPath
    }
    $null = New-Item -ItemType Directory -Path "$stage\LICENSES" -Force
    foreach ($file in @('LICENSE', 'NOTICE', 'THIRD_PARTY_NOTICES.md', 'LICENSES\LGPL-3.0-only.txt', 'LICENSES\QT_THIRD_PARTY_NOTICES.md')) {
        Copy-Item -LiteralPath "$root\$file" -Destination "$stage\$file"
    }
    $executables = @(Get-ChildItem -LiteralPath $stage -Recurse -File -Filter '*.exe')
    if ($executables.Count -ne 3 -or
        $executables.FullName -notcontains "$stage\landremote-qt.exe" -or
        $executables.FullName -notcontains "$stage\landremote.exe" -or
        $executables.FullName -notcontains "$stage\landremote-update.exe") {
        throw 'Unexpected executables in staged package.'
    }
    foreach ($name in @('qt.conf','platforms\qwindows.dll','Qt6Quick.dll','qml\QtQuick\Controls\Basic\qmldir','qml\QtQuick\Layouts\qmldir','qml\QtQuick\Window\qmldir')) {
        if (!(Test-Path -LiteralPath "$stage\$name" -PathType Leaf)) { throw "Missing runtime: $name" }
    }
    Get-FileHash -LiteralPath ($executables.FullName) -Algorithm SHA256
    if ($Archive) {
        Compress-Archive -LiteralPath $stage -DestinationPath $zip -CompressionLevel Optimal -ErrorAction Stop
        Get-FileHash -LiteralPath $zip -Algorithm SHA256
    }
} finally {
    $env:Path = $oldPath
    Pop-Location
}
