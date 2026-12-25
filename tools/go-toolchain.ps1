# Shared by the media backend, detached updater and offline release signer.
function Resolve-LandRemoteGo {
    $localGo = Join-Path $PSScriptRoot '..\.local\go\bin\go.exe'
    foreach ($candidate in @($env:GO, $localGo)) {
        if ($candidate -and (Test-Path -LiteralPath $candidate -PathType Leaf)) {
            return (Resolve-Path -LiteralPath $candidate).Path
        }
    }
    $command = Get-Command go.exe -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
    if (!$command) { throw 'Go not found. Set GO to go.exe or add Go to PATH (see BUILDING.md).' }
    return $command.Source
}
