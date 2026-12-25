# Build release files only. The compiler never runs the installer.
[CmdletBinding()]
param(
    [string]$Version = '0.2.0',
    [string]$Commit = '',
    [string]$DefaultUpdateRepo = '',
    [string]$DefaultUpdateMirror = '',
    [string]$QtRoot = $env:QT_ROOT,
    [string]$MingwBin = $env:MINGW_BIN,
    [string]$InnoCompiler = '',
    [Parameter(Mandatory)][string]$OutputDir,
    [switch]$Archive,
    [string]$DefaultUpdatePublicKey = '',
    [string]$ReleaseSigningKey = ''
)
$ErrorActionPreference = 'Stop'
if ([string]::IsNullOrWhiteSpace($QtRoot) -or !(Test-Path -LiteralPath $QtRoot -PathType Container)) {
    throw 'Provide -QtRoot or set QT_ROOT to an existing Qt SDK directory (see BUILDING.md).'
}
if ([string]::IsNullOrWhiteSpace($MingwBin) -or !(Test-Path -LiteralPath $MingwBin -PathType Container)) {
    throw 'Provide -MingwBin or set MINGW_BIN to an existing MinGW bin directory (see BUILDING.md).'
}
if (!$InnoCompiler) {
    $InnoCompiler = Join-Path ${env:ProgramFiles(x86)} 'Inno Setup 6\ISCC.exe'
    if (!(Test-Path -LiteralPath $InnoCompiler -PathType Leaf)) {
        $InnoCompiler = (Get-Command ISCC.exe -ErrorAction Stop).Source
    }
}
$compiler = (Resolve-Path -LiteralPath $InnoCompiler).Path
$output = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDir)
if (Test-Path -LiteralPath $output) { throw 'OutputDir must be a new directory.' }
if ($Version -notmatch '\Av?[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?\z') {
    throw 'Expected a release version such as 1.2.3 or 1.2.3-dev.'
}

$Version = $Version -creplace '^v', ''

function Invoke-ReleaseSign([string[]]$Arguments) {
    $oldCgo = $env:CGO_ENABLED
    $oldGoPath = $env:GOPATH
    Push-Location -LiteralPath $root
    try {
        $env:CGO_ENABLED = '0'
        if (Test-Path -LiteralPath (Join-Path $root '.local\gopath') -PathType Container) {
            $env:GOPATH = Join-Path $root '.local\gopath'
        }
        & $go run ./tools/release-sign @Arguments
        if ($LASTEXITCODE -ne 0) { throw "release-sign $($Arguments[0]) failed (exit $LASTEXITCODE)." }
    } finally {
        $env:CGO_ENABLED = $oldCgo
        $env:GOPATH = $oldGoPath
        Pop-Location
    }
}

if ($ReleaseSigningKey) {
    if (!(Test-Path -LiteralPath $ReleaseSigningKey -PathType Leaf)) { throw 'ReleaseSigningKey file not found.' }
    $resolvedKey = (Resolve-Path -LiteralPath $ReleaseSigningKey).Path
    $root = Split-Path $PSScriptRoot -Parent
    . "$PSScriptRoot\go-toolchain.ps1"
    $go = Resolve-LandRemoteGo
    $derivedPublicKey = Invoke-ReleaseSign @('pubkey', '-key', $resolvedKey)
    if (!$DefaultUpdatePublicKey) {
        $DefaultUpdatePublicKey = $derivedPublicKey
    } elseif (($DefaultUpdatePublicKey -split ',') -cnotcontains $derivedPublicKey) {
        throw 'ReleaseSigningKey does not match DefaultUpdatePublicKey.'
    }
}

# Stage outside the release directory so it contains only artifacts and checksums.
$temp = [IO.Path]::GetFullPath([IO.Path]::GetTempPath())
$scratch = Join-Path $temp ("landremote-build-" + [guid]::NewGuid().ToString('N'))
$null = New-Item -ItemType Directory -Path $scratch
try {
    $stage = Join-Path $scratch "LandRemote-$Version-x64"
    $package = @{
        Version = $Version
        Commit = $Commit  # package-qt-windows resolves an empty revision once for Qt and Go
        DefaultUpdateRepo = $DefaultUpdateRepo
        DefaultUpdateMirror = $DefaultUpdateMirror
        DefaultUpdatePublicKey = $DefaultUpdatePublicKey
        QtRoot = $QtRoot
        MingwBin = $MingwBin
        BuildDirectory = (Join-Path $scratch 'build')
        PackageDirectory = $stage
        Archive = $Archive
    }
    & "$PSScriptRoot\package-qt-windows.ps1" @package
    $null = New-Item -ItemType Directory -Path $output
    & $compiler "/DMyAppVersion=$Version" "/DSourceDir=$stage" "/DOutputDir=$output" "$PSScriptRoot\installer\LandRemote.iss"
    if ($LASTEXITCODE -ne 0) { throw "ISCC failed (exit $LASTEXITCODE)." }
    $files = @(Join-Path $output "LandRemote-Setup-$Version-x64.exe")
    if ($Archive) {
        # An optional local archive stays outside the release directory.
        if (Test-Path -LiteralPath "$output.zip") { throw 'Archive already exists.' }
        Copy-Item -LiteralPath "$stage.zip" -Destination "$output.zip"
    }
    $lines = foreach ($file in $files) {
        $digest = (Get-FileHash -LiteralPath $file -Algorithm SHA256).Hash.ToLowerInvariant()
        "$digest  $(Split-Path $file -Leaf)"
    }
    $sums = Join-Path $output 'SHA256SUMS.txt'
    Set-Content -LiteralPath $sums -Value $lines -Encoding Ascii
    if ($ReleaseSigningKey) {
        $signature = Join-Path $output 'SHA256SUMS.txt.sig'
        Invoke-ReleaseSign @('sign', '-key', $resolvedKey, '-version', $Version, '-sums', $sums, '-out', $signature)
        Invoke-ReleaseSign @('verify', '-pub', $DefaultUpdatePublicKey, '-version', $Version, '-sums', $sums, '-sig', $signature)
    }
} finally {
    $resolved = (Resolve-Path -LiteralPath $scratch).Path
    if ($resolved -eq $scratch -and (Split-Path $resolved -Parent) -eq $temp.TrimEnd('\')) {
        Remove-Item -LiteralPath $resolved -Recurse -Force
    }
}
