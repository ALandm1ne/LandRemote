# Run from PowerShell: .\tools\media-go.ps1 test -count=1 ./...
# Process-scoped toolchain setup only.
$ErrorActionPreference = 'Stop'
$root = Split-Path $PSScriptRoot -Parent
. "$PSScriptRoot\go-toolchain.ps1"
if ($env:ZIG -and (Test-Path -LiteralPath $env:ZIG -PathType Leaf)) {
    $zig = (Resolve-Path -LiteralPath $env:ZIG).Path
} else {
    $zig = Get-ChildItem -LiteralPath (Join-Path $root '.local') -Directory -Filter 'zig-*' -ErrorAction SilentlyContinue |
        Sort-Object Name | ForEach-Object { Join-Path $_.FullName 'zig.exe' } |
        Where-Object { Test-Path -LiteralPath $_ -PathType Leaf } | Select-Object -First 1
    if (!$zig) {
        $zig = (Get-Command zig.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1).Source
    }
}
if (!$zig) { throw 'Zig not found. Set ZIG to zig.exe or add Zig to PATH (see BUILDING.md).' }
$go = Resolve-LandRemoteGo
$names = 'CC','CXX','CGO_ENABLED','GOPATH','ZIG_GLOBAL_CACHE_DIR','ZIG_LOCAL_CACHE_DIR'
$before = @{}
foreach ($name in $names) { $before[$name] = [Environment]::GetEnvironmentVariable($name, 'Process') }
Push-Location $root
try {
    # Go splits CC at spaces, but correctly handles a double-quoted executable.
    $env:CC = '"' + $zig + '" cc'
    $env:CXX = '"' + $zig + '" c++'
    $env:CGO_ENABLED = '1'
    if (Test-Path -LiteralPath (Join-Path $root '.local\gopath') -PathType Container) {
        $env:GOPATH = Join-Path $root '.local\gopath'
    }
    $env:ZIG_GLOBAL_CACHE_DIR = Join-Path $root '.local\zig-cache'
    $env:ZIG_LOCAL_CACHE_DIR = $env:ZIG_GLOBAL_CACHE_DIR
    & $go @args
    $exitCode = $LASTEXITCODE
} finally {
    Pop-Location
    foreach ($name in $names) { [Environment]::SetEnvironmentVariable($name, $before[$name], 'Process') }
}
exit $exitCode
