[CmdletBinding()]
param(
    [string]$OutputDir = (Join-Path $PSScriptRoot '..\.local\ui-matrix'),
    [string]$BuildDir = (Join-Path $PSScriptRoot '..\.local\qt-build-ui'),
    [string]$QtPrefix = $(if ($env:QT_ROOT) { $env:QT_ROOT } else { $env:QTDIR }),
    [string]$MingwBin = $env:MINGW_BIN
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
if ([string]::IsNullOrWhiteSpace($QtPrefix) -or !(Test-Path -LiteralPath $QtPrefix -PathType Container)) {
    throw 'Provide -QtPrefix or set QT_ROOT / QTDIR to an existing Qt SDK directory (see BUILDING.md).'
}
$BuildDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BuildDir)
$OutputDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($OutputDir)
$pathEntries = @("$QtPrefix\bin")
if (![string]::IsNullOrWhiteSpace($MingwBin)) {
    $pathEntries += $MingwBin
}
$pathEntries += $env:PATH
$changes = @{
    PATH = ($pathEntries -join ';')
    QT_QPA_PLATFORM = 'offscreen'
    QT_QUICK_BACKEND = 'software'
    QT_QUICK_CONTROLS_STYLE = 'Basic'
    QT_QPA_FONTDIR = "$env:WINDIR\Fonts"
    QML_DISABLE_DISK_CACHE = '1'
    QT_FORCE_STDERR_LOGGING = '1'
    QT_SCALE_FACTOR = '1'
    LANDREMOTE_UI_MATRIX_DIR = $OutputDir
}
$previous = @{}
try {
    foreach ($name in $changes.Keys) {
        $previous[$name] = [Environment]::GetEnvironmentVariable($name)
        [Environment]::SetEnvironmentVariable($name, $changes[$name])
    }
    if (!(Test-Path -LiteralPath "$BuildDir\CMakeCache.txt")) {
        cmake -S "$root\desktop\qt" -B $BuildDir -G Ninja "-DCMAKE_PREFIX_PATH=$QtPrefix" -DCMAKE_CXX_COMPILER=g++ -DLANDREMOTE_BUILD_TESTS=ON
        if ($LASTEXITCODE) { throw "CMake configuration failed ($LASTEXITCODE)" }
    }
    cmake --build $BuildDir --target shell_test
    if ($LASTEXITCODE) { throw "shell_test build failed ($LASTEXITCODE)" }
    Push-Location -LiteralPath "$BuildDir\tests"
    try {
        foreach ($scale in @('1', '1.25', '1.5')) {
            $env:QT_SCALE_FACTOR = $scale
            $percent = [int]([double]::Parse($scale, [Globalization.CultureInfo]::InvariantCulture) * 100)
            $env:LANDREMOTE_UI_MATRIX_DIR = Join-Path $OutputDir "$percent"
            Write-Host "Rendering $percent% into $env:LANDREMOTE_UI_MATRIX_DIR"
            & '.\shell_test.exe' uiMatrix
            if ($LASTEXITCODE) { throw "Screenshot run failed at $percent% ($LASTEXITCODE)" }
        }
    } finally {
        Pop-Location
    }
} finally {
    foreach ($name in $previous.Keys) {
        [Environment]::SetEnvironmentVariable($name, $previous[$name])
    }
}
