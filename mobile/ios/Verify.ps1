# Read-only source checks for the M1 worktree. Run from any directory.
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest
$root = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../..'))
$utf8 = [Text.UTF8Encoding]::new($false, $true)
function Require-Condition([bool]$condition, [string]$detail) {
    if (-not $condition) { throw "Verification failed - $detail" }
}
function Read-Source([string]$path) {
    return [IO.File]::ReadAllText((Join-Path $root $path), $utf8)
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

# --no-optional-locks prevents a git index refresh. Never examine Android content.
$outside = @(git --no-optional-locks -C $root status --porcelain=v1 --untracked-files=all -- . ':(exclude)mobile/android/**' ':(exclude)mobile/ios/**')
Require-Condition ($LASTEXITCODE -eq 0 -and $outside.Count -eq 0) "Changes outside the two mobile roots - $outside"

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

$files = @(Get-ChildItem -LiteralPath $PSScriptRoot -File -Force -Recurse)
$ios = @{}
$count = 0
foreach ($file in $files) {
    Require-Condition ($file.FullName.StartsWith($PSScriptRoot + [IO.Path]::DirectorySeparatorChar)) $file.FullName
    $relative = $file.FullName.Substring($PSScriptRoot.Length + 1).Replace('\','/')
    $source = $utf8.GetString([IO.File]::ReadAllBytes($file.FullName))
    Require-Condition ($source.Length -gt 0 -and [int]$source[0] -ne 0xfeff -and
        -not $source.Contains([char]13) -and -not $source.Contains([char]0) -and
        $source[$source.Length-1] -eq [char]10) "UTF-8 / BOM / LF - $relative"
    $ios[$relative] = $source
    if ($file.Extension -in '.swift','.h','.mm','.metal','.pbxproj') {
        Test-Delimiters $source $relative
        $count++
    }
}
Write-Output "PASS scope, $($files.Count) UTF-8 LF files, $count balanced sources"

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
foreach ($word in 'VideoBridge.h','Info.plist','CONTROLLER_FRAMEWORK_DIR','Controller.xcframework/ios-arm64') {
    Require-Condition ($pbx.Contains($word)) "Project missing $word"
}
Write-Output "PASS Info.plist and scheme XML, $($objects.Count) unique PBX objects, sources and fixtures"

$wire = $ios['Sources/LandRemoteCore/WireCodec.swift']
$client = Read-Source 'mobile/controller/client.go'
$events = Read-Source 'mobile/controller/events.go'
$sink = Read-Source 'mobile/controller/sink.go'
$header = Read-Source 'internal/viewerwire/header.go'
$au = Read-Source 'internal/viewerwire/au.go'
$config = Read-Source 'internal/viewerwire/config.go'
$receipt = Read-Source 'internal/viewerwire/receipt.go'
$native = $ios['App/ControllerClient.swift']

function Test-Schema([string]$name, [string]$go, [int]$expected) {
    $body = if ($name -eq 'ControllerStatus') { Require-Match $go '(?s)json.Marshal\(struct \{(.*?)\}' }
            else { Require-Match $go "(?s)type $name struct \{(.*?)\}" }
    $goKeys = @([regex]::Matches($body, 'json:"(\w+)(,string|,omitempty)?"') | ForEach-Object { $_.Groups[1].Value })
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
    foreach ($property in [regex]::Matches($swiftBody, 'public (?:let|var) ([\w, ]+): (\w+)')) {
        foreach ($field in $property.Groups[1].Value.Split(',')) {
            $properties.Add($field.Trim(), $property.Groups[2].Value)
        }
    }
    Require-Condition ($properties.Count -eq $expected) "$name stored properties"
    $goTypes = @{bool='Bool';string='String';uint32='UInt32';uint64='UInt64';int64='Int64';int='Int'}
    foreach ($key in $goKeys) {
        $type = Require-Match $body ('(\w+)\s+' + [char]96 + 'json:"' + $key + '(?:,string|,omitempty)?"')
        $coding = if ($swift.Contains('"' + $key + '"')) {
            Require-Match $swift ('(\w+)\s*=\s*"' + $key + '"')
        } else { $key }
        Require-Condition ($coding -ieq $key.Replace('_','') -and $properties.ContainsKey($coding) -and
            $properties[$coding] -ceq $goTypes[$type]) "$name.$key coding key or type"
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
foreach ($command in 'status','set_budget','set_profile','connect','disconnect','submit_present') {
    Require-Condition ($client.Contains('case "'+$command+'":') -and $wire.Contains('encode("'+$command+'", forKey: .command)')) "Command $command"
}
foreach ($key in 'command','profile','peer','budget','present') {
    Require-Condition ($client.Contains('fields["'+$key+'"]') -and $wire.Contains('forKey: .'+$key+')')) "Command field $key"
}
foreach ($event in 'OnState(stateJSON string)','OnVideoConfig(configJSON string, budgetJSON string)','OnVideoAU(packet []byte) int32','OnError(code string, message string)') {
    Require-Condition ($events.Contains($event)) $event
}
foreach ($selector in 'onState(_ stateJSON: String?)','onVideoConfig(_ configJSON: String?, budgetJSON: String?)','onVideoAU(_ packet: Data?) -> Int32','onError(_ code: String?, message: String?)','ControllerNewClient(directory, events, &error)','client.request(requestJSON)','client.setForeground(active)','client.sendViewerFrame(frame)','client.close()') {
    Require-Condition ($native.Contains($selector)) $selector
}
foreach ($signature in 'NewClient(stateDir string, events Events) (*Client, error)','Request(requestJSON string) string','SetForeground(active bool) error','Close() error','SendViewerFrame(frame []byte) error') {
    Require-Condition (($client+$sink).Contains($signature)) $signature
}
Write-Output 'PASS six exact Go schemas, quoted decimal types, six commands and gomobile signatures'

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
Write-Output 'PASS kind 31/32/33, all 8 + 48 byte offsets, flags and the 62-byte Go AU2 golden packet'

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
Write-Output 'PASS VT, Metal and shader source markers. Swift, Apple builds and device behavior remain untested.'
