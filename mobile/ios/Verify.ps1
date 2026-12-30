# Static iOS controller contract checks for the mobile worktree. Run from any directory.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
$utf8 = [Text.UTF8Encoding]::new($false, $true)
function Require-Condition([bool]$condition, [string]$detail) {
    if (-not $condition) { throw "Verification failed - $detail" }
}
function Read-Source([string]$path) {
    return [IO.File]::ReadAllText((Join-Path $root $path), $utf8).Replace("`r`n", "`n")
}
function Require-Match([string]$source, [string]$pattern) {
    $found = [regex]::Match($source, $pattern)
    Require-Condition $found.Success "Missing pattern $pattern"
    return $found.Groups[1].Value
}
function Compare-Names([string[]]$left, [string[]]$right, [string]$name) {
    Require-Condition ($left.Count -gt 0 -and $left.Count -eq $right.Count) "$name name count"
    $diff = Compare-Object -ReferenceObject $left -DifferenceObject $right -CaseSensitive
    Require-Condition (-not $diff) "$name different names $diff"
}

# Limit even untracked source discovery to this milestone. Exclude SwiftPM and Xcode outputs.
$paths = @(git --no-optional-locks -C $root ls-files --cached --others --exclude-standard -- mobile/ios/ .github/workflows/ios.yml)
Require-Condition ($LASTEXITCODE -eq 0 -and $paths -contains '.github/workflows/ios.yml') 'iOS checkout'
$workflow = Read-Source '.github/workflows/ios.yml'
foreach ($marker in 'macos-15','-target=ios/arm64','-iosversion=16.0','REQUIRE_CONTROLLER','LD_GENERATE_MAP_FILE=YES',
    'ControllerNewClientWithSecrets','default.metallib','LandRemote-iOS-Alpha-arm64-unsigned.ipa','SHA256SUMS.txt') {
    Require-Condition ($workflow.Contains($marker)) "Missing workflow marker $marker"
}

function Test-Delimiters([string]$source, [string]$file) {
    # Strip comments, multiline literals, Swift raw JSON strings and ordinary strings.
    $pattern = '(?s)/\*.*?\*/|//[^\r\n]*|""".*?"""|#".*?"#|"(?:\\.|[^"\\])*"'
    $code = [regex]::Replace($source, $pattern, '')
    Require-Condition (-not $code.Contains('"') -and -not $code.Contains('/*')) "Unclosed literal in $file"
    $stack = [Collections.Generic.Stack[char]]::new()
    foreach ($m in [regex]::Matches($code, '[()\[\]{}]')) {
        $open = '([{'.IndexOf($m.Value)
        if ($open -ge 0) {
            $stack.Push(')]}'[$open])
        } else {
            Require-Condition ($stack.Count -gt 0 -and $stack.Pop() -eq $m.Value) "Delimiter $file offset $($m.Index)"
        }
    }
    Require-Condition ($stack.Count -eq 0) "Unclosed delimiter $file"
}

$files = @($paths | Where-Object { $_.StartsWith('mobile/ios/') } | ForEach-Object {
    Get-Item -LiteralPath (Join-Path $root $_) -Force
})
$ios = @{}
$count = 0
foreach ($file in $files) {
    Require-Condition ($file.FullName.StartsWith($PSScriptRoot + [IO.Path]::DirectorySeparatorChar)) $file.FullName
    $relative = $file.FullName.Substring($PSScriptRoot.Length + 1).Replace('\','/')
    $source = $utf8.GetString([IO.File]::ReadAllBytes($file.FullName)).Replace("`r`n", "`n")
    Require-Condition ($source.Length -gt 0 -and [int]$source[0] -ne 0xfeff -and
        -not $source.Contains([char]13) -and -not $source.Contains([char]0) -and
        $source[$source.Length-1] -eq [char]10) "UTF-8 / BOM / LF - $relative"
    $ios[$relative] = $source
    if ($file.Extension -in '.swift','.h','.mm','.metal','.pbxproj') {
        Test-Delimiters $source $relative
        $count++
    }
}
Write-Output "PASS scope, $($files.Count) UTF-8 files (CRLF normalized), $count balanced sources"
if (Get-Command swiftc -ErrorAction SilentlyContinue) {
    foreach ($group in 'App/', 'Sources/LandRemoteCore/', 'Sources/LandRemoteVideo/', 'Tests/') {
        $sources = @($ios.Keys | Where-Object { $_.StartsWith($group) -and $_.EndsWith('.swift') } |
            ForEach-Object { Join-Path $PSScriptRoot $_ })
        & swiftc -frontend -parse @sources
        Require-Condition ($LASTEXITCODE -eq 0) "Swift syntax $group"
    }
    Write-Output 'PASS Swift frontend parse'
} else {
    Write-Output 'SKIP swiftc unavailable. Delimiter checks only, compilation and XCTest require CI.'
}

$pbx = $ios['LandRemote.xcodeproj/project.pbxproj']
[xml]$scheme = $ios['LandRemote.xcodeproj/xcshareddata/xcschemes/LandRemote.xcscheme']
[xml]$info = $ios['Info.plist']
Require-Condition ($null -ne $info.SelectSingleNode('//key[text()="NSLocalNetworkUsageDescription"]/following-sibling::*[1][self::string]')) 'LAN usage'
Require-Condition ($info.SelectNodes('//key[text()="UISupportedInterfaceOrientations~ipad"]/following-sibling::*[1]/string').Count -eq 4) 'iPad rotation'
$objects = @{}
foreach ($m in [regex]::Matches($pbx, '(?m)^\s*([A-F0-9]{24}) /\* (.+?) \*/ = \{isa = (\w+);(.*)$')) {
    $objects.Add($m.Groups[1].Value, $m)
}
Require-Condition ($objects.Count -gt 0) 'PBX objects'
foreach ($m in [regex]::Matches($pbx, '\b[A-F0-9]{24}\b')) {
    Require-Condition ($objects.ContainsKey($m.Value)) "Broken PBX reference $m"
}
foreach ($entry in $scheme.SelectNodes('//BuildableReference')) {
    $target = $objects[$entry.BlueprintIdentifier]
    Require-Condition ($target.Groups[3].Value -eq 'PBXNativeTarget' -and $entry.BlueprintName -ceq $target.Groups[2].Value) 'scheme target'
}
$built = @{}
foreach ($m in $objects.Values) {
    $isa = $m.Groups[3].Value
    if ($isa -eq 'PBXFileReference' -and $m.Value.Contains('sourceTree = SOURCE_ROOT')) {
        $path = Require-Match $m.Value 'path = "([^"]+)"'
        Require-Condition (Test-Path -LiteralPath (Join-Path $PSScriptRoot $path) -PathType Leaf) "Missing $path"
    }
    if ($isa -in 'PBXSourcesBuildPhase','PBXResourcesBuildPhase') {
        foreach ($ref in [regex]::Matches($m.Groups[4].Value, '\b[A-F0-9]{24}\b')) {
            $fileRef = Require-Match $objects[$ref.Value].Value 'fileRef = ([A-F0-9]{24})'
            $path = Require-Match $objects[$fileRef].Value 'path = "([^"]+)"'
            $built.Add($path, $m.Groups[2].Value)
        }
    }
}
foreach ($path in $ios.Keys) {
    if ($path -eq 'Package.swift' -or $path -notmatch '\.(swift|mm|metal)$') { continue }
    $expected = if ($path.StartsWith('Tests/')) { 'LandRemoteCoreTests' }
                elseif ($path.StartsWith('Sources/LandRemoteCore/')) { 'LandRemoteCore' }
                else { 'LandRemote' }
    Require-Condition ($built[$path] -ceq "$expected Sources") "Uncompiled $path"
}
foreach ($fixture in 'viewport-geometry','unicode-policy','viewer-pipe-v2') {
    Require-Condition ($built["../../testdata/$fixture-golden.json"] -eq 'LandRemoteCoreTests Resources') "Fixture $fixture"
}
foreach ($word in 'VideoBridge.h','Info.plist','CONTROLLER_FRAMEWORK_DIR','Controller.xcframework/ios-arm64',
    '"SWIFT_ACTIVE_COMPILATION_CONDITIONS[sdk=iphoneos*]" = "$(inherited) REQUIRE_CONTROLLER"',
    '"OTHER_LDFLAGS[sdk=iphoneos*]" = ("$(inherited)", "-lc++", "-lresolv", "-framework", "Controller")') {
    Require-Condition ($pbx.Contains($word)) "Project missing $word"
}
Write-Output "PASS Info.plist and scheme XML, $($objects.Count) unique PBX objects, sources and fixtures"

$wire = $ios['Sources/LandRemoteCore/WireCodec.swift'] + $ios['Sources/LandRemoteCore/ControlWire.swift']
$client = Read-Source 'mobile/controller/client.go'
$secrets = Read-Source 'mobile/controller/secrets.go'
$keychain = $ios['App/KeychainAdapter.swift']
$events = Read-Source 'mobile/controller/events.go'
$mediaGo = Read-Source 'mobile/controller/media_control.go'
$displayGo = Read-Source 'mobile/controller/display_control.go'
$peerGo = Read-Source 'mobile/controller/peer_status.go'
$sink = Read-Source 'mobile/controller/sink.go'
$header = Read-Source 'internal/viewerwire/header.go'
$au = Read-Source 'internal/viewerwire/au.go'
$config = Read-Source 'internal/viewerwire/config.go'
$receipt = Read-Source 'internal/viewerwire/receipt.go'
$native = $ios['App/ControllerClient.swift']

function Test-Schema([string]$name, [string]$go, [int]$expected, [string]$goName = $name) {
    $body = if ($name -eq 'ControllerStatus') { Require-Match $go '(?s)json.Marshal\(struct \{(.*?)\}' }
            else { Require-Match $go "(?s)type $goName struct \{(.*?)\}" }
    $goKeys = @([regex]::Matches($body, 'json:"(\w+)(,string|,omitempty)?"') | ForEach-Object { $_.Groups[1].Value })
    if ($name -eq 'DisplayStateSnapshot') {
        # The event discriminator belongs to OnState only. Queries use the same snapshot without it.
        Require-Condition ($body.Contains('json:"event,omitempty"') -and $go.Contains('d.snapshot("display_state")') -and
            $wire.Contains('event == "display_state"') -and $wire.Contains('additionalKeys: ["event"]')) 'Display callback'
        $goKeys = @($goKeys | Where-Object { $_ -cne 'event' })
    }
    $swift = Require-Match $wire "(?s)struct $name\b.*?enum CodingKeys: [^{]+\{(.*?)\}"
    $swiftKeys = @($swift -split '[,\n]' | ForEach-Object {
        $field = $_.Trim() -creplace '^case ', ''
        if ($field) { ($field -split '\s*=\s*')[-1].Trim('"') }
    })
    Require-Condition ($goKeys.Count -eq $expected) "$name Go field count"
    Compare-Names $goKeys $swiftKeys $name
    $swiftBody = Require-Match $wire "(?s)struct $name\b(.*?)public enum CodingKeys"
    # A matching key set alone would miss crossed CodingKeys assignments or
    # a lossy integer type. Expand grouped Swift declarations before comparing.
    $properties = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::Ordinal)
    foreach ($property in [regex]::Matches($swiftBody, 'public (?:let|var) ([\w, ]+): (\[\w+\]|\w+)')) {
        foreach ($field in $property.Groups[1].Value.Split(',')) {
            $properties.Add($field.Trim(), $property.Groups[2].Value)
        }
    }
    Require-Condition ($properties.Count -eq $expected) "$name stored properties"
    $goTypes = @{bool='Bool';string='String';uint32='UInt32';uint64='UInt64';int64='Int64';int='Int';float64='Double'
                 '[]uint32'='[Int]';'[]displayMode'='[DisplayMode]';safeInsets='MobileSafeArea'}
    if ($name -in 'DisplayMode','MobileSafeArea','DisplayStateSnapshot') {
        Require-Condition ($wire.Contains('UInt32(exactly: value)') -and $wire.Contains('allSatisfy(fitsUInt32)')) 'Display integer range'
        $goTypes.uint32 = 'Int'
    }
    foreach ($key in $goKeys) {
        $type = Require-Match $body ('((?:\[\])?\w+)\s+' + [char]96 + 'json:"' + $key + '(?:,string|,omitempty)?"')
        $coding = if ($swift.Contains('"' + $key + '"')) {
            Require-Match $swift ('(\w+)\s*=\s*"' + $key + '"')
        } else { $key }
        $swiftType = if ($key -eq 'orientation' -and $type -eq 'string') { 'DisplayOrientation' }
                     elseif ($name -eq 'PeerStatusSnapshot' -and $key -eq 'state' -and $type -eq 'string') { 'PeerAvailabilityState' }
                     else { $goTypes[$type] }
        Require-Condition ($coding -ieq $key.Replace('_','') -and $properties.ContainsKey($coding) -and
            $properties[$coding] -ceq $swiftType) "$name.$key coding key or type"
    }
    $decimal = @([regex]::Matches($body, 'json:"(\w+),string"') | ForEach-Object { $_.Groups[1].Value })
    $wrapped = @([regex]::Matches($swiftBody, '@WireDecimal public var (\w+):') | ForEach-Object { $_.Groups[1].Value })
    if ($decimal.Count -or $wrapped.Count) { Compare-Names $decimal $wrapped "$name decimal" }
    foreach ($key in $decimal) {
        $type = if ($key -in 'receivedNs','captureNs') { 'Int64' } else { 'UInt64' }
        Require-Condition ($swiftBody.Contains("var $key" + ": $type")) "$name signedness $key"
    }
}
Test-Schema VideoConfig $config 20
Test-Schema ConfigAck $config 4
Test-Schema PresentReceipt $receipt 10
Test-Schema ControllerStatus $client 6
Test-Schema DecodeLimits (Read-Source 'internal/clientcore/budget.go') 10
Test-Schema DecodeBudget (Read-Source 'internal/media/limits.go') 9
Test-Schema PeerRecord (Read-Source 'internal/rendezvous/identity.go') 8
Test-Schema PeerStatusSnapshot $peerGo 6 peerStatus
Test-Schema PresentationID (Read-Source 'internal/viewerwire/presentation_v3.go') 8
Test-Schema SessionNetworkStats $mediaGo 18 sessionStatsResponse
Test-Schema DisplayStateSnapshot $displayGo 20 displayState
Test-Schema DisplayMode $displayGo 3 displayMode
Test-Schema MobileSafeArea $displayGo 4 safeInsets

# The grouped Request case must actually dispatch to manage. Check each
# handler's field accesses or string allowlist and its Swift encoding.
function Get-Branches([string]$method, [string]$source = $client) {
    $body = Require-Match $source ('(?ms)^func \(c \*Client\) ' + $method + '\(.*?switch cmd \{(.*?)^\t\}')
    $branches = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::Ordinal)
    foreach ($match in [regex]::Matches($body, '(?ms)^\tcase "(.+?)":\s*(.*?)(?=^\tcase |^\tdefault:|\z)')) {
        foreach ($name in ($match.Groups[1].Value -split '", "')) {
            $branches.Add($name, $match.Groups[2].Value.Trim())
        }
    }
    return $branches
}
$dispatch = Get-Branches 'Request'
$handlers = Get-Branches 'manage'
$displayHandlers = Get-Branches 'displayRequest' $displayGo
$management = 'configure_signal','get_signal_config','import_signal_config','confirm_pair','list_peers','upsert_peer','revoke_peer','pair'
$control = 'set_render_caps','submit_foreground','bind_text_target','cancel_text_target'
$commands = [ordered]@{
    set_network='network'; get_signal_config=''; import_signal_config='bundle,token'; confirm_pair='peer_id'
    status=''; probe_peer_statuses=''; disconnect=''; set_budget='budget'; set_profile='profile'; connect='peer,read_only,control_mode'
    stats=''; set_media_prefs='target_bitrate_mbps,max_fps'; set_audio='enabled,muted'
    set_display_enabled='enabled,peer_id'; get_display_state=''; restore_display=''
    set_super_screen='enabled,width,height,dpi,orientation,cutout_avoidance,remember,mobile_safe_area'
    submit_present='present'; submit_touch_tap='x,y'; submit_text_commit='editorGeneration,editRevision,actionID,presentId,text'
    set_render_caps='reliableRenderReceipt,supportsReorderID'
    submit_foreground='challengeId,presentId,auSeq,visibilityEpoch,windowGeneration,focusGeneration'
    bind_text_target='editorGeneration,presentId'; cancel_text_target='editorGeneration'
    configure_signal='url,cert_pin,token'; list_peers=''; upsert_peer='peer'; revoke_peer='peer_id'; pair='code,host_hint'
}
$goOnly = 'set_transfer_enabled','transfer_list_dir','transfer_upload','transfer_download','transfer_cancel','transfer_status'
Require-Condition ($client.Contains('fields["command"]') -and $dispatch.Count -eq (29 + $goOnly.Count)) 'Request dispatch'
Compare-Names (@($commands.Keys) + $goOnly) @($dispatch.Keys) 'Go dispatch'
$statusReply = Require-Match $peerGo '(?s)func peerStatusesJSON\(statuses \[\]peerStatus, retryable bool\).*?json.Marshal\(struct \{(.*?)\}'
Compare-Names @('ok','statuses','retryable') @([regex]::Matches($statusReply, 'json:"(\w+)"') | ForEach-Object { $_.Groups[1].Value }) 'Peer status reply'
Require-Condition ($dispatch['probe_peer_statuses'].Contains('return c.probePeerStatuses()') -and
    $statusReply -cmatch 'OK\s+bool\s+\x60json:"ok"' -and
    $statusReply -cmatch 'Statuses\s+\[\]peerStatus\s+\x60json:"statuses"' -and
    $statusReply -cmatch 'Retryable\s+bool\s+\x60json:"retryable"' -and
    $wire.Contains('scanner.check(keys: ["ok", "statuses", "retryable"])') -and
    $wire -cmatch 'struct StatusesReply: Decodable \{\s+let statuses: \[PeerStatusSnapshot\]\s+let retryable: Bool\s+\}' -and
    $wire.Contains('decoder.decode(StatusesReply.self, from: data)') -and
    $wire.Contains('return .statuses(reply.statuses, retryable: reply.retryable)') -and
    $native.Contains('start(.probePeerStatuses, network: network)')) 'Peer status probe and reply'
Compare-Names @('set_display_enabled','get_display_state','set_super_screen','restore_display') @($displayHandlers.Keys) 'Display commands'
foreach ($name in $displayHandlers.Keys) {
    Require-Condition ($dispatch[$name] -ceq 'return c.displayRequest(cmd, fields)') "Go dispatch $name"
}
foreach ($name in $management) {
    Require-Condition ($dispatch[$name] -ceq 'return c.manage(cmd, fields)') "Go dispatch $name"
}
foreach ($name in $control) {
    Require-Condition ($dispatch[$name] -ceq 'return c.controlRequest(cmd, fields)') "Go dispatch $name"
}
Compare-Names $management @($handlers.Keys) 'management commands'
$encoded = @([regex]::Matches($wire, 'encode\("(\w+)", forKey: \.command\)') | ForEach-Object { $_.Groups[1].Value })
Compare-Names (@($commands.Keys) + 'submit_text_commit') $encoded 'Swift requests including unbound text probe'
$controlGo = Read-Source 'mobile/controller/control.go'
Require-Condition ($dispatch['submit_text_commit'].Contains('return c.controlRequest(cmd, fields)') -and
    $controlGo.Contains('ValidateInteractiveTextInput') -and $controlGo.Contains('delete(f, "text")') -and
    $controlGo.Contains('decimal(n) != s') -and $controlGo.Contains('len(fields) != len(names)')) 'Go bound text and canonical IDs'
$requestKeys = Require-Match $wire '(?s)enum ControllerCommand:.*?enum CodingKeys: [^{]+\{(.*?)\}'
foreach ($command in $commands.Keys) {
    $branch = if ($command -cin $management) { $handlers[$command] }
              elseif ($displayHandlers.ContainsKey($command)) { $displayHandlers[$command] }
              else { $dispatch[$command] }
    $strings = [regex]::Match($branch, 'stringArgs\(fields, (.*?)\)')
    if ($command -eq 'connect') {
        Require-Condition ($branch.Contains('fields["peer"]') -and $branch.Contains('len(fields) == 1') -and $branch.Contains('return c.connect(peer, false)')) 'Go arity connect'
        Require-Condition ($branch.Contains('len(fields) == 3') -and $branch.Contains('return c.connect(peer, true)') -and
            $branch.Contains('string(fields["read_only"]) == "false"') -and $branch.Contains('"desktop"') -and
            $wire.Contains('mode: SessionMode = .readOnly') -and $wire.Contains('object.encode("desktop", forKey: .controlMode)')) 'Explicit control opt-in'
        $argsGo = @([regex]::Matches($branch, 'fields\["(\w+)"\]') | ForEach-Object { $_.Groups[1].Value } | Select-Object -Unique)
    } elseif ($command -in 'set_media_prefs','set_audio') {
        $method = if ($command -eq 'set_audio') { 'setAudio' } else { 'setMediaPrefs' }
        Require-Condition ($branch -ceq "return c.$method(fields)") "Go dispatch $command"
        $body = Require-Match $mediaGo ("(?ms)^func \(c \*Client\) $method\(.*?\{(.*?)^\}")
        Require-Condition ($body.Contains('len(fields) == 0 || len(fields) > 2')) "Go arity $command"
        $argsGo = @([regex]::Matches($body, 'case "(\w+)":') | ForEach-Object { $_.Groups[1].Value })
        $reply = @([regex]::Matches($body, 'json:"(\w+)"') | ForEach-Object { $_.Groups[1].Value })
        $expected = if ($command -eq 'set_audio') { 'ok','enabled','muted' } else { 'ok','target_bitrate_mbps','requested_fps_cap' }
        Compare-Names $expected $reply "$command reply"
        Require-Condition ($wire.Contains('scanner.check(keys: ["' + ($expected -join '", "') + '"])')) "Swift $command reply"
    } elseif ($command -eq 'set_display_enabled') {
        $body = Require-Match $displayGo '(?ms)^func \(c \*Client\) setDisplayEnabled\(.*?\{(.*?)^\}'
        Require-Condition ($branch.Contains('return c.setDisplayEnabled(fields)') -and
            $body.Contains('len(f) != 1') -and $body.Contains('len(f) != 2')) 'Go display toggle'
        $argsGo = @([regex]::Matches($body, 'f\["(\w+)"\]') | ForEach-Object { $_.Groups[1].Value })
    } elseif ($command -eq 'set_super_screen') {
        $body = Require-Match $displayGo '(?ms)^func parseSuperScreen\(.*?\{(.*?)^\}'
        Require-Condition ($branch.Contains('parseSuperScreen(fields)') -and $body.Contains('len(sides) != 4')) 'Go super screen'
        $argsGo = @([regex]::Matches($body, 'case "(\w+)":') | ForEach-Object { $_.Groups[1].Value })
    } elseif ($command -eq 'set_render_caps') {
        $caps = Require-Match $controlGo '(?s)if cmd == "set_render_caps" \{(.*?)s := c.controlSession'
        Require-Condition ($caps.Contains('len(f) != 2')) 'Render caps arity'
        $argsGo = @([regex]::Matches($caps, 'f\["(\w+)"\]') | ForEach-Object { $_.Groups[1].Value })
    } elseif ($command -in $control -or $command -eq 'submit_text_commit') {
        $names = Require-Match $controlGo ('(?s)case "' + $command + '":.*?readIDs\(f, (.*?)\)')
        $argsGo = @([regex]::Matches($names, '"(\w+)"') | ForEach-Object { $_.Groups[1].Value })
        if ($command -eq 'submit_text_commit') { $argsGo += 'text' }
    } elseif ($strings.Success) {
        $argsGo = @([regex]::Matches($strings.Groups[1].Value, '"(\w+)"') | ForEach-Object { $_.Groups[1].Value })
    } else {
        $argsGo = @([regex]::Matches($branch, 'fields\["(\w+)"\]') | ForEach-Object { $_.Groups[1].Value } | Select-Object -Unique)
        Require-Condition ($branch.Contains("len(fields) != $($argsGo.Count)")) "Go arity $command"
    }
    Require-Condition (($argsGo -join ',') -ceq $commands[$command]) "Go arguments $command"
    if ($command -in 'submit_touch_tap','submit_text_commit') {
        Require-Condition ($branch.Contains('return readOnly')) "Input guard $command"
    }
    $swift = Require-Match $wire ('(?s)encode\("' + $command + '", forKey: \.command\)(.*?)(?=\n        case |\n        [}])')
    $argsSwift = @([regex]::Matches($swift, 'forKey: \.(\w+)') | ForEach-Object {
        $key = $_.Groups[1].Value
        $mapping = [regex]::Match($requestKeys, ('\b' + $key + '\s*=\s*"(\w+)"'))
        if ($mapping.Success) { $mapping.Groups[1].Value } else { $key }
    })
    if ($command -eq 'set_network') {
        Require-Condition ($wire.Contains('encodeNil(forKey: .network)')) 'Explicit network revocation'
        $argsSwift = @($argsSwift | Select-Object -Unique)
    }
    Require-Condition (($argsSwift -join ',') -ceq $commands[$command]) "Swift arguments $command"
}
foreach ($command in 'list_peers','pair') {
    $type,$id,$value = if ($command -eq 'pair') { 'PairResult','peer_id','sas' } else { 'PeerList','device_id','peers' }
    $goKeys = @([regex]::Matches($handlers[$command], 'json:"(\w+)(?:,omitempty)?"') | ForEach-Object { $_.Groups[1].Value })
    $expectedKeys = @('ok',$id,$value)
    if ($command -eq 'list_peers') { $expectedKeys += 'pending_sas' }
    Compare-Names $expectedKeys $goKeys "$command reply"
    $keys = Require-Match $wire ("(?s)struct $type\b.*?enum CodingKeys: [^{]+\{(.*?)\}")
    Require-Condition ($keys.Contains('"' + $id + '"') -and $keys.Contains($value) -and
        $wire.Contains("decoder.decode($type.self, from: data)")) "$command Swift reply"
}
Require-Condition ($client -cmatch 'success\s+= \x60\{"ok":true\}\x60') 'Go success reply'
$screen = $ios['App/App.swift'] + $ios['App/DeviceHome.swift']
$wireTests = $ios['Tests/LandRemoteCoreTests/WireCodecTests.swift']
foreach ($operation in 'getSignalConfig','importSignalConfig','confirmPair','configureSignal','listPeers','upsertPeer','revokePeer','pair') {
    Require-Condition ($screen.Contains(".$operation") -and
        $wireTests.Contains("ControllerCommand.$operation")) "$operation workbench and tests"
}
Require-Condition ($screen -match 'SecureField\("\u4ee4\u724c' -and $screen -match 'SecureField\("\u914d\u5bf9\u7801' -and
    $screen -match 'SecureField\("\u914d\u5bf9\u7801[^\n]*\n\s*TextField\("[^"]*\u76f4\u8fde\u5730\u5740' -and
    -not ($screen + $native).Contains('ReadOnlyProbe')) 'Protected fields and pairing code first'
foreach ($pattern in '\u786e\u8ba4\u5b89\u5168\u7801\u4e00\u81f4','\u64a4\u9500\u914d\u5bf9','\u540c\u65f6\u6e05\u9664\u5df2\u4fdd\u5b58\u4ee4\u724c','\u5bfc\u5165\u914d\u7f6e','\u53ea\u8bfb\u89c2\u5bdf','\u6062\u590d\u9ed8\u8ba4 / \u6e05\u9664',
    'pendingSAS','getSignalConfig','NavigationSplitView','NavigationStack') {
    Require-Condition ($screen -cmatch $pattern) "Missing Chinese UI or management flow $pattern"
}
Require-Condition ($ios['Info.plist'] -match 'LandRemote \u9700\u8981\u8bbf\u95ee\u672c\u5730\u7f51\u7edc.*\u6388\u6743\u63a7\u5236.*Windows' -and
    $ios['Info.plist'].Contains('UIApplicationSupportsIndirectInputEvents</key><true/>')) 'Chinese LAN prompt and indirect events'
Require-Condition ($wire.Contains('encodeIfPresent(token') -and $wire.Contains('pending_sas') -and
    $wire.Contains('case signal(SignalSummary)') -and $wire.Contains('case budget(DecodeBudget)')) 'M1 replies'
foreach ($path in 'App/ActionBar.swift','App/RemoteCanvas.swift','App/NetworkObserver.swift','App/SceneOwner.swift') {
    Require-Condition ($ios[$path] -match '[\u4e00-\u9fff]') "Chinese UI in $path"
}
$failures = Require-Match $wire '(?s)enum ControllerFailure: [^{]+\{(.*?)\}'
foreach ($code in 'pair_auth_failed','pair_tls_failed','pair_timeout','pair_code_invalid','pair_network_denied') {
    $member = Require-Match $failures ('case (\w+) = "' + $code + '"')
    Require-Condition ($client.Contains('"error":"' + $code + '"') -and $wireTests.Contains('"' + $code + '"') -and
        $native.Contains('case .' + $member + ': self = .' + $member) -and
        $native -cmatch ('case ' + $member + ' = "[^"]*[\u4e00-\u9fff]')) "Pair diagnostics $code"
}
$observer = $ios['App/NetworkObserver.swift']
$snapshot = $ios['Sources/LandRemoteCore/NetworkSnapshot.swift']
$networkTests = $ios['Tests/LandRemoteCoreTests/NetworkSnapshotTests.swift']
foreach ($marker in 'path.usesInterfaceType(.cellular)', '!path.isExpensive, !cellular',
    'nic.type == .wifi || nic.type == .wiredEthernet', 'Self.addresses(on: nic.name',
    'String(cString: entry.ifa_name) == name', 'IFF_RUNNING', 'proxy != .blocked',
    'vpnDetected: tunnel || proxy == .local') {
    Require-Condition ($observer.Contains($marker)) "Physical LAN $marker"
}
Require-Condition ($snapshot.Contains('name.hasPrefix("en")') -and $snapshot.Contains('!cellular && Self.eligible') -and
    $snapshot.Contains('IPLiteral.v4(host)?.first == 127') -and $screen.Contains('owner.path.vpnDetected') -and
    -not $observer.Contains('!path.usesInterfaceType(.other)') -and
    $networkTests.Contains('testVPNWithPhysicalLANAndCellularRevocation') -and
    $networkTests.Contains('cellular: true, vpnDetected: true), .publish(nil)') -and
    $networkTests.Contains('testLoopbackAndScopedProxyPolicy')) 'VPN coexistence and revocation'
$egress = Read-Source 'mobile/controller/egress.go'
$ports = Read-Source 'mobile/controller/ports.go'
Require-Condition ($egress.Contains('net.Dialer{LocalAddr: &net.TCPAddr{IP: local.AsSlice()}}') -and
    $egress.Contains('src.AddrPort().Addr().Unmap() != local') -and
    $ports.Contains('settings.SetNet(nw)') -and $ports.Contains('name == policy.Interface') -and
    $ports.Contains('settings.SetIPFilter') -and $ports.Contains('a.Unmap() == local')) 'Go physical source binding'
Write-Output 'PASS physical LAN, VPN coexistence, cellular revocation and pairing diagnostic source checks'
foreach ($code in 'store_locked','secret_store_unavailable','peer_revoked','peer_unknown','signal_unavailable',
    'pair_failed','busy','closed','read_only','platform_unavailable','unverified_budget','not_ready','invalid_present',
    'sas_unconfirmed','invalid_request','store_error','network_unavailable','retirement_failed','session_failed') {
    $member = if ($code.Contains('_')) { Require-Match $failures ('case (\w+) = "' + $code + '"') } else { $code }
    $goCode = $client.Contains('"error":"' + $code + '"') -or $code -in 'network_unavailable','retirement_failed' -or
        ($code -eq 'session_failed' -and $client.Contains('OnError("session_failed"'))
    Require-Condition ($goCode -and $failures.Contains($member) -and
        $native.Contains('case .' + $member + ':')) "Controller error $code"
}
foreach ($event in 'OnState(stateJSON string)','OnVideoConfig(configJSON string, budgetJSON string)','OnVideoAU(packet []byte) int32','OnError(code string, message string)') {
    Require-Condition ($events.Contains($event)) $event
}
foreach ($event in 'OnAudioConfig(configJSON string)','OnAudioPacket(packet []byte)','func (c *Client) SetAudioEvents(events AudioEvents)') {
    Require-Condition ($events.Contains($event)) $event
}
Require-Condition ($displayGo.Contains('"error":"display_unavailable"') -and
    $failures.Contains('case displayUnavailable = "display_unavailable"') -and
    $native.Contains('case .displayUnavailable:') -and $native.Contains('WireCodec.stateEvent(') -and
    $wire.Contains('"display_switching"')) 'Display state and errors'
$store = Require-Match $secrets '(?s)type SecretStore interface \{(.*?)\}'
$methods = @($store.Trim() -split '\r?\n' | ForEach-Object { $_.Trim() })
Compare-Names @('Available() bool','Get(key string) ([]byte, error)','Put(key string, value []byte) error','Delete(key string) error') $methods 'Go SecretStore'
foreach ($selector in 'KeychainAdapter: ControllerSecretStoreProtocol','func available() -> Bool','func get(_ key: String?) throws -> Data',
    'func put(_ key: String?, value: Data?) throws','func delete(_ key: String?) throws',
    'errSecItemNotFound','errSecInteractionNotAllowed','kSecAttrAccessibleWhenUnlockedThisDeviceOnly') {
    Require-Condition ($keychain.Contains($selector)) $selector
}
Require-Condition ($native.Contains('let secrets = KeychainAdapter()') -and
    -not $native.Contains('ControllerNewClient(')) 'Protected controller constructor'
foreach ($selector in 'onState(_ stateJSON: String?)','onVideoConfig(_ configJSON: String?, budgetJSON: String?)','onVideoAU(_ packet: Data?) -> Int32','onError(_ code: String?, message: String?)','ControllerNewClientWithSecrets(directory, secrets, events, &error)','client.request(requestJSON)','client.setForeground(active)','client.sendViewerFrame(frame)','client.close()',
    'ControllerAudioEventsProtocol','onAudioConfig(_ configJSON: String?)','onAudioPacket(_ packet: Data?)','client.setAudioEvents(events)') {
    Require-Condition ($native.Contains($selector)) $selector
}
foreach ($signature in 'func NewClientWithSecrets(stateDir string, secrets SecretStore, events Events) (*Client, error)','Request(requestJSON string) string','SetForeground(active bool) error','Close() error','SendViewerFrame(frame []byte) error') {
    Require-Condition (($client+$sink).Contains($signature)) $signature
}
Write-Output 'PASS 13 Go schemas, 29 request commands, media, display, peer, status and pairing replies, NewClientWithSecrets, SecretStore and gomobile signatures'

Require-Condition ($header.Contains('HeaderSize = 8') -and $wire.Contains('headerSize = 8') -and
    $au.Contains('AU2HeaderSize = 48') -and $wire.Contains('au2HeaderSize = 48')) 'Header sizes'
Require-Condition ((Read-Source 'internal/media/types.go').Contains('MaxAU = 4 << 20') -and
    $wire.Contains('maxAU = 4 << 20') -and (Read-Source 'internal/viewerwire/limits.go') -cmatch 'MaxJSON\s+= 65536' -and
    $wire.Contains('maxJSON = 65_536')) 'Wire bounds'
$kinds = Require-Match $header '(?s)const \(\s*(KindHello Kind = iota \+ 1.*?)\)'
$ids = @([regex]::Matches($kinds, '(?m)^\s*Kind(\w+)') | ForEach-Object { $_.Groups[1].Value })
$corpus = Read-Source 'testdata/viewer-pipe-v2-golden.json' | ConvertFrom-Json
foreach ($key in 'videoAU2','configAck','present2') {
    $id = [int]$corpus.messageIds.$key
    Require-Condition ($ids[$id-1] -eq $key -and $wire.Contains("$key = $id") -and $id -in 31,32,33) "Kind $key"
}
foreach ($field in 'UInt32.self, 0','UInt16.self, 4','UInt16.self, 6') {
    Require-Condition ($wire.Contains("little($field)")) "LE header $field"
}
foreach ($field in 'Uint32(b[:])','Uint16(b[4:])','Uint16(b[6:])') {
    Require-Condition ($header.Contains("binary.LittleEndian.$field")) "Go header $field"
}
$fields = @('epoch UInt64 0 Epoch','configId UInt32 8 ConfigID','flags UInt32 12 flags','seq UInt64 16 Seq',
    'rawRtp90k UInt32 24 RawRTP90k','reserved UInt32 28 reserved','receivedNs Int64 32 ReceivedNS','captureNs Int64 40 CaptureNS')
foreach ($item in $fields) {
    $key,$type,$offset,$goName = $item.Split(' ')
    $slice = if ($offset -eq '0') { 'b' } else { "b[$offset" + ':]' }
    $read = if ($type -eq 'UInt32') { 'le.Uint32' } else { 'le.Uint64' }
    $call = "$read($slice)"
    if ($type -eq 'Int64') { $call = "int64($call)" }
    if ($key -eq 'flags') { $call = "flags := $call" }
    elseif ($key -eq 'reserved') { $call += ' != 0' }
    else { $call = "$goName" + ": $call" }
    Require-Condition (($au -creplace ' +',' ').Contains($call) -and $wire.Contains("let $key = read($type.self, $offset)")) $item
}
Require-Condition ($au -cmatch 'flagTagged\s+= 1' -and $au -cmatch 'flagIDR\s+= 2' -and
    $wire.Contains('tagged: flags & 1 != 0') -and $wire.Contains('isIDR: flags & 2 != 0') -and
    $wire.Contains('flags & ~3 == 0, reserved == 0') -and $wire.Contains('annexB: Data(bytes: base.advanced(by: start)')) 'Flags and copy'
$test = Read-Source 'internal/viewerwire/golden_test.go'
$hex = (Require-Match $test '(?s)func TestMobileAU2Golden.*?const want = (.*?)wire, err') -replace '[^0-9a-f]',''
$literal = Require-Match $ios['Tests/LandRemoteCoreTests/WireCodecTests.swift'] '(?s)mobileAU = Data\(\[(.*?)\]\)'
$actual = -join ($literal -split ',' | ForEach-Object { ([byte]$_.Trim()).ToString('x2') })
Require-Condition ($hex -ceq $actual -and $hex.Length -eq 124) 'Go AU2 golden bytes'
foreach ($entry in 'clearInput 5','present3 37','mappedPointer 56','inputEvent2 60') {
    $key,$id = $entry.Split(' ')
    $matchesGo = if ([int]$id -lt 42) { $ids[[int]$id-1] -eq $key } else { $header -match "Kind$key\s+Kind = $id\b" }
    Require-Condition ($matchesGo -and $sink -match "case viewerwire.Kind$key" -and $wire.Contains("$key = $id") -and
        $wire.Contains(".$key")) "Control kind $key"
}
$inputGo = Read-Source 'internal/viewerwire/input_v3.go'
foreach ($type in 'InputEvent2','MappedPointer') {
    $goBody = Require-Match $inputGo ("(?s)type $type struct \{(.*?)\}")
    $fieldsGo = @([regex]::Matches($goBody, 'json:"(\w+)"') | ForEach-Object { $_.Groups[1].Value })
    $bodies = @([regex]::Matches($wire, 'fields = \[(.*?)\]') | Where-Object { $_.Value.Contains('"button"') -eq ($type -eq 'MappedPointer') })
    Require-Condition ($bodies.Count -eq $(if ($type -eq 'MappedPointer') { 1 } else { 2 })) "$type bodies"
    foreach ($body in $bodies) {
        $fieldsSwift = @([regex]::Matches($body.Value, '"(\w+)":') | ForEach-Object { $_.Groups[1].Value })
        Compare-Names $fieldsGo $fieldsSwift $type
    }
}
foreach ($event in 'control_state','frame_geometry','source_state','foreground_challenge','foreground_verified','text_state') {
    Require-Condition ($events.Contains('"' + $event + '"') -and $wire.Contains('"' + $event + '"')) "Callback $event"
}
Write-Output 'PASS kinds 5/31/32/33/37/56/60, input shapes, callbacks, AU2 offsets, flags and Go golden packet'

$tests = $ios['Tests/LandRemoteCoreTests/ViewportGeometryTests.swift']
foreach ($word in '../../testdata/viewport-geometry-golden.json','for fixture in fixtures','for sample in fixture.samples','sample.expected','UInt64(sample.revision)') {
    Require-Condition ($tests.Contains($word)) "Geometry coverage $word"
}
$cases = Read-Source 'testdata/viewport-geometry-golden.json' | ConvertFrom-Json
$samples = 0
foreach ($case in $cases) {
    Require-Condition ($tests.Contains($case.name)) $case.name
    foreach ($sample in $case.samples) {
        $samples++
        $valid = [uint64]$case.revision -ne 0 -and [uint64]$case.revision -eq [uint64]$sample.revision
        $x,$y = $sample.point
        if ($case.PSObject.Properties['holes']) {
            foreach ($hole in $case.holes) {
                if ($x -ge $hole[0] -and $x -lt ($hole[0]+$hole[2]) -and $y -ge $hole[1] -and $y -lt ($hole[1]+$hole[3])) {
                    $valid = $false
                }
            }
        }
        foreach ($i in 0,1) {
            $p = [double]$sample.point[$i] - $case.dest[$i]
            $d = [double]$case.dest[$i+2]
            $s = [double]$case.source[$i+2]
            if ($p -lt 0 -or $p -ge $d) { $valid = $false }
            $offset = if ($s -eq 1 -or $d -eq 1) { 0 } else { [math]::Floor([math]::Min($p,$d-1)*($s-1)/($d-1)+0.5) }
            if ($null -ne $sample.expected) {
                Require-Condition (($case.source[$i]+$offset) -eq $sample.expected[$i]) "$($case.name) axis $i"
            }
        }
        Require-Condition ($valid -eq ($null -ne $sample.expected)) "$($case.name) rejection"
    }
}
Require-Condition ($cases.Count -ge 4 -and $samples -ge 23) 'Missing samples'
Write-Output "PASS independent PowerShell replay of $samples samples in $($cases.Count) geometry cases"

$video = $ios['VideoBridge.mm']
$videoSink = $ios['App/VideoSink.swift']
Require-Condition ($video.Contains('LRFrameResultSuperseded') -and
    $videoSink.Contains('presented: result == .shown && visible') -and
    $videoSink.Contains('if result == .failed && self.current(token)') -and
    $videoSink.Contains('self.table.shown == token') -and
    $videoSink.Contains('stamp - token.arrival < FrameTable.freshness')) 'Presentation eligibility'
foreach ($token in 'kVTVideoDecoderSpecification_RequireHardwareAcceleratedVideoDecoder','kVTDecompressionPropertyKey_UsingHardwareAcceleratedVideoDecoder','VTDecompressionSessionWaitForAsynchronousFrames','CMVideoFormatDescriptionCreateFromH264ParameterSets','CFSwapInt32HostToBig','CVMetalTextureCacheCreateTextureFromImage','MTLPixelFormatR8Unorm','MTLPixelFormatRG8Unorm','addPresentedHandler','addCompletedHandler','!frame.presented || !frame.completed','CMVideoFormatDescriptionGetCleanAperture') {
    Require-Condition ($video.Contains($token)) $token
}
foreach ($entry in 'lrVideoVertex','lrYUV709') {
    Require-Condition ($video.Contains($entry) -and $ios['Sources/LandRemoteVideo/Shaders/YUV709.metal'].Contains($entry)) $entry
}
foreach ($size in '3840, 2160','2560, 1600','2560, 1440','1920, 1088','1280, 720') {
    foreach ($fps in 60,30) {
        Require-Condition ($video.Contains("{$size, $fps, {0x67, 0x64, 0x00, 0x34")) "High 5.2 $size $fps"
    }
}
foreach ($marker in 'VTIsHardwareDecodeSupported','CVPixelBufferCreate','drainGeneration(session, format, nil)',
    'height == 1088 ? 1080','kCVPixelBufferMetalCompatibilityKey') {
    Require-Condition ($video.Contains($marker)) "Probe $marker"
}
$life = $ios['Sources/LandRemoteCore/ControllerLifecycle.swift']
Require-Condition ($life.Contains('try client.close()') -and $life.Contains('status.state == "closed"') -and
    $life.Contains('0.020') -and $life.Contains('native.wait') -and $videoSink.Contains('effective?.permits')) 'Close and budget'
Write-Output 'PASS Chinese UI, SAS, signal, close drain, High 5.2 trials, VT, Metal and shader source checks'

$desktop = $ios['App/DesktopControl.swift']
$canvas = $ios['App/RemoteCanvas.swift']
$scene = $ios['App/SceneOwner.swift']
$bar = $ios['App/ActionBar.swift']
$gate = $ios['Sources/LandRemoteCore/InputGate.swift']
$editor = $ios['Sources/LandRemoteCore/LocalEditor.swift']
$keyboard = $ios['Sources/LandRemoteCore/KeyboardMapper.swift']
Require-Condition ($ios['Package.swift'].Contains('path: "Sources/LandRemoteCore"') -and
    $ios['Package.swift'].Contains('path: "Tests/LandRemoteCoreTests"')) 'SwiftPM paths'
Require-Condition ($screen.Contains('owner.connect()') -and $screen.Contains('owner.connect(mode: .desktop)') -and
    $screen -match '\u89e6\u63a7\u4e0e\u952e\u9f20\u63a7\u5236' -and $bar -match '\u63a7\u5236\u4e2d' -and
    $life -match '(?s)try client.setForeground\(true\).*?DecodeSelection.intersect.*?status.verified.*?if mode == .desktop.*?submit\(\.setRenderCaps.*?submit\(\.connect') 'Explicit desktop, checked hardware and foreground'
Require-Condition ($native.Contains('state.readOnly == (session.mode == .readOnly)') -and
    $video.Contains('frame.auSeq = auSeq') -and $video.Contains('finish(result, frame.auSeq') -and
    $ios['VideoBridge.h'].Contains('submit(_:idr:auSeq:completion:)') -and
    $videoSink.Contains('seq != token.seq') -and $videoSink.Contains('geometry.auSeq == au.seq') -and
    $videoSink.Contains('geometry.provisional != au.tagged') -and $videoSink.Contains('session.mode == .desktop') -and
    $videoSink.Contains('WireCodec.frame(receipt)')) 'Mode isolation, AU and render identity'
foreach ($marker in 'gate.begin','gate.observe','gate.verified','gate.answer','gate.allowsInput','gate.pause()',
    'gate.setForeground(false)','live(shown, time)','source.sameMapping','guard bootstrapped','5_000_000_000',
    '.submitForeground(','.bindTextTarget(','.cancelTextTarget(','.submitTextCommit(') {
    Require-Condition ($desktop.Contains($marker)) "Desktop control $marker"
}
foreach ($marker in 'WireCodec.present3','WireCodec.frame(event, id: id)','held.record(event)','held.releases',
    'inputGeneration = UUID()','ticket == inputGeneration','250_000_000','100_000_000','grant?.text == true') {
    Require-Condition ($native.Contains($marker)) "Serial writer $marker"
}
Require-Condition ($gate.Contains('verifiedAt = lastIssue') -and $gate.Contains('let verifiedAt, now >= verifiedAt') -and
    [regex]::Matches($native,'WireCodec\.clearInput\(\)').Count -eq 1 -and
    $native -match '(?s)func close\(completion:.*?if mode == .desktop .*?WireCodec.clearInput\(\).*?handle.retire' -and
    $scene -match '(?s)func resized\(.*?control\?\.pause\(\).*?video.resize\(switching: display.busy \|\| control\?\.waitingForDisplay == true\)' -and
    $scene.Contains('protectedDataWillBecomeUnavailableNotification') -and $scene.Contains('revokeNetwork: true')) 'Resize releases vs terminal clear'
foreach ($marker in 'pressesBegan','pressesEnded','pressesCancelled','key.keyCode.rawValue','UIHoverGestureRecognizer',
    'UIPanGestureRecognizer','allowedScrollTypesMask','scroll.allowedTouchTypes = []','.indirectPointer',
    'buttonMask','.secondary','multipleContacts','pointer.bind','pointer.hover','pointer.down','pointer.up','.wheel(') {
    Require-Condition ($canvas.Contains($marker)) "Canvas $marker"
}
foreach ($shortcut in 'Esc','Tab','Backspace','Enter','Ctrl','Alt','Shift','Win','Ctrl+C','Ctrl+V','Ctrl+Z','Alt+Tab') {
    Require-Condition ($keyboard.Contains('"' + $shortcut + '"')) "HID shortcut $shortcut"
}
Require-Condition ($bar -match '\u53d1\u9001\u6587\u5b57' -and [regex]::Matches($bar,'control\.sendText\(\)').Count -eq 1 -and
    $bar.Contains('textViewDidEndEditing') -and $desktop.Contains('field.markedTextRange == nil') -and
    $desktop.Contains('editor.claim(action)') -and $desktop.Contains('pending?.action == action') -and
    $editor.Contains('text.utf8.count <= 256') -and $editor.Contains('text.utf16.count <= 64') -and
    $editor.Contains('UnicodePolicy.init') -and ($desktop+$native+$canvas+$bar) -notmatch 'UIPasteboard|UIKeyCommand\(') 'Explicit local draft and HID scope'
Write-Output 'PASS desktop lifecycle, single writer, input leases, pointer, keyboard and bound text source checks'

$audio = $ios['App/AudioPlayer.swift']
$opus = $ios['Sources/LandRemoteCore/OpusAudio.swift']
$display = $ios['Sources/LandRemoteCore/SuperScreen.swift']
$settings = $ios['App/SessionSettings.swift']
$diagnostics = $ios['App/Diagnostics.swift']
Require-Condition ($ports.Contains('binary.BigEndian.PutUint16(frame[0:2], packet.SequenceNumber)') -and
    $ports.Contains('binary.BigEndian.PutUint32(frame[2:6], packet.Timestamp)') -and
    $ports.Contains('copy(frame[6:], packet.Payload)') -and $ports.Contains('len(packet.Payload) > 4096') -and
    $opus.Contains('headerSize = 6') -and $opus.Contains('maxPayload = 4_096') -and
    $opus.Contains('UInt16(bigEndian:') -and $opus.Contains('UInt32(bigEndian:') -and
    $opus.Contains('fromByteOffset: 2') -and $opus.Contains('dropFirst(Self.headerSize)') -and
    $native.Contains('packet.withUnsafeBytes') -and $native.Contains('client.setAudioEvents(nil)')) 'Opus packet layout and ownership'
$format = Require-Match $ports 'ae\.OnAudioConfig\(.([^\r\n]+).\)'
Require-Condition ($ios['Tests/LandRemoteCoreTests/OpusAudioTests.swift'].Contains($format) -and
    $audio.Contains('kAudioFormatOpus') -and $audio.Contains('AVAudioConverter(') -and
    $audio.Contains('AVAudioPlayerNode()') -and $audio.Contains('AVAudioEngine()') -and
    $audio.Contains('OpusJitterQueue()') -and $native.Contains('audio.stop()')) 'Opus format, player and teardown'
Require-Condition ($life -match '(?s)submit\(\.setAudio\(enabled: true.*?if mode == .desktop.*?submit\(\.setDisplayEnabled\(enabled: true\).*?submit\(\.connect' -and
    -not $life.Contains('setSuperScreen') -and $desktop.Contains('transition.permitsInput') -and
    $native.Contains('displayTicket == displayGeneration') -and $display.Contains('avoidCutout = false') -and
    $display.Contains('guard enabled || confirmation != nil') -and $canvas.Contains('window.safeAreaInsets') -and
    $canvas.Contains('screen.nativeScale') -and $canvas.Contains('screen.nativeBounds') -and
    $scene.Contains('session.request(.getDisplayState)') -and $settings.Contains('confirmation: remember') -and
    $settings.Contains('owner.restoreDisplay()')) 'Super Screen negotiation, consent, physical pixels and switch fence'
Require-Condition ($screen -match '\u8fdb\u5165\u684c\u9762' -and $screen -match '\u4ec5\u89c2\u770b' -and
    $desktop.Contains('UIDevice.current.userInterfaceIdiom == .pad') -and $desktop.Contains('TouchMode.load(peer:') -and
    $canvas.Contains('control.directTouch') -and $bar.Contains('ShortcutEditor(') -and
    $keyboard.Contains('chordError') -and $scene.Contains('session.request(.stats)') -and
    $scene.Contains('ThermalPolicy.liveCap') -and $scene.Contains('session.request(.setMediaPrefs(') -and
    $scene.Contains('session.request(.setAudio(muted:') -and $videoSink.Contains('meter.present(') -and
    $diagnostics.Contains('NetworkHUD') -and $settings.Contains('1...300') -and
    ($ios.Keys | Where-Object { $_ -match '\.(swift|mm|h)$' } | ForEach-Object { $ios[$_] }) -join '' -notmatch 'UIPasteboard|NSPasteboard') 'Mobile session surface and media controls'
Write-Output 'PASS Opus packet, playback, diagnostics, thermal cap, per-peer input, shortcuts and Super Screen source checks'

$availability = $ios['Sources/LandRemoteCore/PeerStatus.swift']
$statusTests = $ios['Tests/LandRemoteCoreTests/PeerStatusTests.swift']
foreach ($state in 'ready','busy','restricted','online','offline','unknown') {
    Require-Condition ($peerGo.Contains('"' + $state + '"') -and $availability.Contains('.' + $state) -and
        $statusTests.Contains('"' + $state + '"')) "Peer availability $state"
}
Require-Condition ($life -cmatch '(?s)case \.pair, \.probePeerStatuses:.*?guard let network.*?submit\(\.setNetwork\(network\).*?submit\(\.setProfile\(""\)' -and
    $screen.Contains('.task(id: probeKey)') -and $screen.Contains('15_000_000_000') -and
    $screen.Contains('probe?.cancel(revokeNetwork: true)') -and $screen.Contains('self.probe === current') -and
    $screen.Contains('DisclosureGroup(') -and $screen.Contains('list.deviceGroups(statuses:') -and
    $screen.Contains('DeviceHome(peer:') -and $screen.Contains('TouchMode.load(peer:') -and
    $screen.Contains('RemoteSound.save(enabled:') -and $screen.Contains('.setDisplayEnabled(enabled: false, peerID:')) 'Peer refresh and device home'
$actions = Require-Match $ios['Sources/LandRemoteCore/Shortcuts.swift'] '(?s)enum SystemAction: [^{]+\{(.*?)var keys:'
$chords = @([regex]::Matches($actions, 'case \w+ = "([^"]+)"') | ForEach-Object { $_.Groups[1].Value })
Compare-Names @('Win+D','Win+Tab','Alt+Tab','Win+Shift+S','Win+L') $chords 'System quick actions'
Require-Condition ($settings.Contains('if owner.mode == .desktop, let control = owner.control') -and
    $settings.Contains('SystemAction.allCases') -and $settings.Contains('control.confirmLock(request)') -and
    $settings -cmatch '\u786e\u5b9a\u9501\u5b9a\u88ab\u63a7\u7535\u8111\uff1f\u9501\u5b9a\u540e\u79fb\u52a8\u7aef\u63a7\u5236\u5c06\u6682\u505c\u3002' -and
    $desktop.Contains('current(systemAction: true)') -and $keyboard.Contains('guard lockRequest == request') -and
    $keyboard.Contains('confirmedLock && keys == [0xe3, 0x0f]')) 'Desktop action and lock confirmation guards'
Write-Output 'PASS peer status refresh, device groups, device home preferences and five guarded system actions'
