// Offline structural checks. No SDK, Gradle, package install or file creation.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { readFileSync, readdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const root = dirname(fileURLToPath(import.meta.url))
const repo = resolve(root, '../..')
const read = file => readFileSync(resolve(repo, file), 'utf8').replace(/\r\n/g, '\n')
const file = (name, source = 'main') => 'app/src/' + source + '/java/landremote/' + name + '.kt'
const expected = [
    '.gitignore', 'settings.gradle.kts', 'build.gradle.kts', 'gradle.properties',
    'app/build.gradle.kts', 'app/src/main/AndroidManifest.xml', 'README.md', 'verify.mjs',
    ...('WireCodec ViewportGeometry FrameTable TouchMapper KeyboardMapper InputGate LocalEditor ' +
        'EditorConnection ControllerClient VideoDecoder ViewerSurface ForegroundOwner KeyStoreAdapter ' +
        'NetworkObserver ThermalBudget ActionBar MainActivity DeviceHome ControlCoordinator ShortcutBar ' +
        'DesktopSession SessionChrome SessionStats FloatingMouse KeyboardDrawer ' +
        'AudioPlayer ShortcutEditor SuperScreenPanel').split(' ').map(name => file(name)),
    ...('WireCodec ViewportGeometry FrameTable TouchMapper KeyboardMapper InputGate LocalEditor ControllerClient ' +
        'KeyStoreAdapter NetworkAndProbe ControlCoordinator ShortcutBar AudioPlayer SuperScreenPanel DeviceHome')
        .split(' ').map(name => file(name + 'Test', 'test')),
    file('ControllerBinding', 'bound'), file('ControllerBinding', 'unbound'),
    file('ReadOnlyTest', 'androidTest'), file('SurfaceProofTest', 'androidTest'), file('ControlSessionTest', 'androidTest'),
]
const git = (...args) => execFileSync('git', ['--no-optional-locks', ...args], { cwd: repo, encoding: 'utf8' })
const status = git('status', '--porcelain=v1', '-z', '--untracked-files=all', '--', 'mobile/android/')
    .split('\0').filter(Boolean)
assert(!status.some(line => line.slice(3).startsWith('mobile/android/') && ![' ', '?'].includes(line[0])),
    'Staged Android change')
const files = new Map()
function collect(dir = '') {
    for (const entry of readdirSync(resolve(root, dir), { withFileTypes: true })) {
        const path = dir + entry.name
        assert(!entry.isSymbolicLink(), 'Symlink ' + path)
        if (entry.isDirectory()) {
            if (!['build', 'app/build', '.gradle', '.kotlin', '.idea'].includes(path)) collect(path + '/')
        } else if (path !== 'local.properties') {
            const bytes = readFileSync(resolve(root, path))
            assert(entry.isFile() && !bytes.includes(13) && !bytes.includes(0) && bytes.at(-1) === 10 && bytes.at(-2) !== 10, path + ' LF')
            assert(!bytes.subarray(0, 3).equals(Buffer.from([239, 187, 191])), path + ' BOM')
            files.set(path, new TextDecoder('utf-8', { fatal: true }).decode(bytes))
        }
    }
}
collect()
assert.deepEqual([...files.keys()].sort(), expected.sort(), 'Unexpected or missing Android source')
console.log('Scope and UTF-8/LF passed for', files.size, 'files. Git checks scoped to mobile/android/.')

// Parse nested comments, raw strings, escaped literals and string template expressions.
function balance(src, path) {
    let i = 0
    const pairs = { '(': ')', '[': ']', '{': '}' }
    const starts = s => src.startsWith(s, i)
    const check = condition => assert(condition, path + ' near line ' + src.slice(0, i).split('\n').length)
    function literal(delimiter) {
        i += delimiter.length
        while (i < src.length && !starts(delimiter)) {
            if (delimiter.length === 1) check(src[i] !== '\n')
            if (delimiter.length === 1 && starts('\\')) i += 2
            else if (delimiter !== "'" && starts('$' + '{')) { i += 2; block('}') }
            else i++
        }
        check(starts(delimiter))
        i += delimiter.length
    }
    function block(end) {
        while (i < src.length) {
            const c = src[i]
            if (starts('//')) {
                while (i < src.length && src[i] !== '\n') i++
            } else if (starts('/*')) {
                let depth = 1
                i += 2
                while (depth && i < src.length) {
                    if (starts('/*')) { depth++; i += 2 }
                    else if (starts('*/')) { depth--; i += 2 }
                    else i++
                }
                check(!depth)
            } else if (c === '"' || c === "'") literal(starts('"""') ? '"""' : c)
            else if (pairs[c]) { i++; block(pairs[c]) }
            else if (')]}'.includes(c)) { check(c === end); i++; return }
            else i++
        }
        check(!end)
    }
    block()
}
let kotlin = 0
for (const [path, src] of files) {
    if (/\.kts?$/.test(path)) { balance(src, path); kotlin++ }
}
const manifest = files.get('app/src/main/AndroidManifest.xml')
// This manifest only uses elements and quoted attributes. Reject other syntax
// in the dependency-free fallback, including malformed or multiple roots.
function checkManifest(xml) {
    const stack = []
    let roots = 0, activities = 0
    const body = xml.replace(/^<\?xml version="1\.0" encoding="utf-8"\?>/, '').trim()
    const tag = /\s*<(\/?)([\w:.-]+)((?:\s+[\w:.-]+="[^"<&]*")*)\s*(\/?)>/y
    while (tag.lastIndex < body.length) {
        const match = tag.exec(body)
        assert(match, 'Malformed manifest XML')
        const [, close, name, attrs, empty] = match
        if (close) {
            assert(!attrs && !empty && stack.pop() === name, 'Mismatched XML tag')
            continue
        }
        const keys = Array.from(attrs.matchAll(/\s+([\w:.-]+)="[^"]*"/g), m => m[1])
        assert.equal(new Set(keys).size, keys.length, 'Duplicate XML attribute')
        if (!stack.length) assert(name === 'manifest' && ++roots === 1)
        if (stack.join('/') === 'manifest/application' && name === 'activity') activities++
        if (!empty) stack.push(name)
    }
    assert(roots === 1 && activities === 1 && !stack.length, 'Manifest structure')
}
try {
    execFileSync(process.platform === 'win32' ? 'powershell.exe' : 'pwsh', [
        '-NoProfile', '-NonInteractive', '-Command',
        "$ErrorActionPreference='Stop'; [xml]$m=Get-Content -Raw -Encoding UTF8 -LiteralPath 'app/src/main/AndroidManifest.xml'; " +
        "if ($m.DocumentElement.Name -ne 'manifest' -or $m.SelectNodes('/manifest/application/activity').Count -ne 1) {throw 'manifest'}"
    ], { cwd: root })
} catch (error) {
    if (error.code !== 'ENOENT') throw error
    checkManifest(manifest)
}
for (const item of ['android.permission.INTERNET', 'android.permission.ACCESS_NETWORK_STATE', 'landremote.MainActivity',
    'android:launchMode="singleTask"', 'orientation|screenSize|screenLayout|smallestScreenSize|keyboard|keyboardHidden']) {
    assert(manifest.includes(item), item)
}
const app = files.get('app/build.gradle.kts')
for (const s of ['compileSdk = 35', 'minSdk = 26', 'targetSdk = 35', 'abiFilters += "arm64-v8a"',
    'versionCode = 3', 'versionName = "0.3.2-alpha.2"', 'gradleProperty("controllerAar")', 'implementation(files(controllerAar))']) assert(app.includes(s), s)
console.log('Balanced', kotlin, 'Kotlin/Gradle files. Manifest parsed and Android settings checked.')

const wire = files.get(file('WireCodec'))
const client = read('mobile/controller/client.go')
const secrets = read('mobile/controller/secrets.go')
const events = read('mobile/controller/events.go')
const sink = read('mobile/controller/sink.go')
const adapter = files.get(file('ControllerBinding', 'bound'))
const callbacks = files.get(file('ControllerClient'))
const tags = body => Array.from(body.matchAll(/json:"(\w+)(?:,(\w+))?"/g), m => m[1])
const part = (text, start, end) => {
    const a = text.indexOf(start), b = text.indexOf(end, a + start.length)
    assert(a >= 0 && b > a, 'Missing block ' + start)
    return text.slice(a, b)
}
const goStruct = (path, name) => part(read(path), 'type ' + name + ' struct {', '\n}')
const decodeKeys = body => Array.from(body.matchAll(/(?:bool|text|int|unsigned|signed|number|uint64|decimalNumber)\("(\w+)"\)/g), m => m[1])
const encodeKeys = body => Array.from(body.matchAll(/"(\w+)" to /g), m => m[1])
const records = [
    ['VideoConfig', goStruct('internal/viewerwire/config.go', 'VideoConfig'), 20],
    ['ConfigAck', goStruct('internal/viewerwire/config.go', 'ConfigAck'), 4],
    ['Present', goStruct('internal/viewerwire/receipt.go', 'PresentReceipt'), 10],
    ['Status', part(client, 'json.Marshal(struct {', '}{true, state'), 6]
]
for (const [name, go, size] of records) {
    const keys = tags(go)
    const decoder = part(wire, 'fun decode' + name + '(', 'fun encode' + name + '(')
    const encoder = part(wire, 'fun encode' + name + '(', '\n    }')
    assert.equal(keys.length, size, name)
    assert(decoder.includes('size(' + size + ')'), name)
    assert.deepEqual(decodeKeys(decoder), keys, name + ' decoder')
    assert.deepEqual(encodeKeys(encoder), keys, name + ' encoder')
    for (const match of go.matchAll(/(u?int64)\s+.*?json:"(\w+),string"/g)) {
        const reader = match[1] === 'uint64' ? 'unsigned' : 'signed'
        assert(decoder.includes(reader + '("' + match[2] + '")'))
        assert(encoder.includes('"' + match[2] + '" to ' + match[2] + '.toString()'))
    }
}
const limits = tags(goStruct('internal/clientcore/budget.go', 'DecodeLimits'))
const budget = tags(goStruct('internal/media/limits.go', 'DecodeBudget'))
assert.equal(budget.length, 9)
assert.deepEqual(limits, ['verified', ...budget])
assert.deepEqual(decodeKeys(part(wire, 'fun Fields.budget(', 'fun DecodeBudget.fields(')), budget)
assert.deepEqual(encodeKeys(part(wire, 'fun DecodeBudget.fields(', 'fun decodeBudget(')), budget)
assert.deepEqual(decodeKeys(part(wire, 'fun decodeLimits(', 'fun encodeLimits(')), ['verified'])
assert.deepEqual(encodeKeys(part(wire, 'fun encodeLimits(', 'fun decodeStatus(')), ['verified'])
// Request delegates eight cases to manage. Check the dispatch as well as each
// branch, including stringArgs allowlists and the read-only input probes.
const management = {
    configure_signal: ['url', 'cert_pin', 'token'], get_signal_config: [],
    import_signal_config: ['bundle', 'token'], list_peers: [], upsert_peer: ['peer'],
    revoke_peer: ['peer_id'], confirm_pair: ['peer_id'], pair: ['code', 'host_hint'],
}
const commands = {
    status: [], stats: [], probe_peer_statuses: [], disconnect: [], set_budget: ['budget'],
    set_profile: ['profile'], set_network: ['network'], connect: ['peer'],
    submit_present: ['present'], submit_touch_tap: ['x', 'y'], submit_text_commit: ['text'], ...management,
}
const request = part(client, 'func (c *Client) Request(', '\n}')
const manage = part(client, 'func (c *Client) manage(', '\n}')
const branches = body => new Map(Array.from(body.matchAll(
    /^\tcase (".+?"):\n([\s\S]*?)(?=^\t(?:case |default:|\}))/gm
), m => [m[1], m[2]]))
const dispatch = branches(request), handlers = new Map()
for (const [names, body] of branches(manage)) {
    for (const name of names.split(', ')) handlers.set(name, body)
}
const group = Object.keys(management).map(key => JSON.stringify(key)).join(', ')
assert(request.includes('fields["command"]') && dispatch.get(group)?.trim() === 'return c.manage(cmd, fields)')
assert.deepEqual([...handlers.keys()].sort(), Object.keys(management).map(key => JSON.stringify(key)).sort())
const control = read('mobile/controller/control.go')
const controlCommands = {
    set_render_caps: ['reliableRenderReceipt', 'supportsReorderID'],
    submit_foreground: ['challengeId', 'presentId', 'auSeq', 'visibilityEpoch', 'windowGeneration', 'focusGeneration'],
    bind_text_target: ['editorGeneration', 'presentId'], cancel_text_target: ['editorGeneration'],
}
const controlGroup = Object.keys(controlCommands).map(key => JSON.stringify(key)).join(', ')
assert.equal(dispatch.get(controlGroup)?.trim(), 'return c.controlRequest(cmd, fields)')
const mediaCommands = {
    set_media_prefs: ['target_bitrate_mbps', 'max_fps'], set_audio: ['enabled', 'muted'],
}
const displayCommands = {
    set_display_enabled: ['enabled', 'peer_id'],
    set_super_screen: ['enabled', 'width', 'height', 'dpi', 'orientation', 'cutout_avoidance', 'mobile_safe_area', 'remember'],
    restore_display: [], get_display_state: [],
}
const names = [...dispatch.keys()].flatMap(k => JSON.parse('[' + k + ']'))
const goOnly = ['set_transfer_enabled', 'transfer_list_dir', 'transfer_upload', 'transfer_download', 'transfer_cancel', 'transfer_status']
assert.equal(names.length, 29 + goOnly.length)
assert.deepEqual(names.sort(), [...Object.keys({ ...commands, ...controlCommands, ...mediaCommands, ...displayCommands }), ...goOnly].sort())
const encodedRequests = Array.from(wire.matchAll(/"command" to "(\w+)"([^]*?)(?=\n    (?:\}|(?:internal |private )?fun ))/g),
    match => [match[1], encodeKeys(match[2])])
function shape(command, args) {
    assert(encodedRequests.some(([name, fields]) => name === command &&
        JSON.stringify(fields) === JSON.stringify(args)), command + ' Kotlin fields: ' + args)
}
const boundText = ['editorGeneration', 'editRevision', 'actionID', 'presentId', 'text']
for (const [cmd, fields] of Object.entries({ ...controlCommands, submit_text_commit: boundText })) {
    shape(cmd, fields)
    if (cmd === 'set_render_caps') {
        const caps = part(control, 'if cmd == "set_render_caps"', 's := c.controlSession()')
        assert(caps.includes('len(f) != 2') && fields.every(k => caps.includes('f["' + k + '"]')))
    } else {
        const branch = branches(control).get(JSON.stringify(cmd))
        const ids = fields.filter(k => k !== 'text').map(k => JSON.stringify(k)).join(', ')
        assert(branch?.includes('readIDs(f, ' + ids + ')') && branch.includes('return readOnly'), cmd)
    }
}
assert(control.includes('ValidateInteractiveTextInput') && control.includes('delete(f, "text")'))
assert(dispatch.get('"submit_text_commit"').includes('return c.controlRequest(cmd, fields)'))
const connect = dispatch.get('"connect"')
assert(connect.includes('len(fields) == 1') && connect.includes('c.connect(peer, false)'))
assert(connect.includes('len(fields) == 3') && connect.includes('c.connect(peer, true)'))
shape('connect', ['peer', 'read_only', 'control_mode'])
for (const [command, args] of Object.entries(commands)) {
    const branch = (Object.hasOwn(management, command) ? handlers : dispatch).get(JSON.stringify(command))
    assert(branch, command + ' Go branch')
    const strings = branch.match(/stringArgs\(fields, (.*?)\)/)
    const fields = strings ? Array.from(strings[1].matchAll(/"(\w+)"/g), m => m[1])
        : [...new Set(Array.from(branch.matchAll(/fields\["(\w+)"\]/g), m => m[1]))]
    shape(command, args)
    if (command === 'connect') {
        assert.deepEqual(fields, ['peer', 'read_only', 'control_mode'])
        continue
    }
    assert.deepEqual(fields, args, command + ' Go fields')
    if (!strings) assert(branch.includes('len(fields) != ' + args.length), command + ' Go arity')
    if (command.startsWith('submit_') && command !== 'submit_present') assert(branch.includes('return readOnly'))
}
assert.deepEqual(encodedRequests.map(([name]) => name).sort(), [...names.filter(name => !goOnly.includes(name)), 'connect', 'submit_text_commit'].sort())
const response = part(wire, 'fun decodeResponse(', '\n    }')
const media = read('mobile/controller/media_control.go')
const display = read('mobile/controller/display_control.go')
const methodName = command => command.replace(/_([a-z])/g, (_, c) => c.toUpperCase())
const fieldCases = body => Array.from(body.matchAll(/^\t\tcase "(\w+)":/gm), match => match[1])
for (const cmd of ['stats', 'probe_peer_statuses', ...Object.keys(mediaCommands), ...Object.keys(displayCommands)]) {
    const call = 'WireCodec.' + methodName(cmd) + '('
    assert(callbacks.includes(call) && files.get(file('WireCodecTest', 'test')).includes(call), cmd + ' client and codec tests')
}
assert(dispatch.get('"probe_peer_statuses"').includes('return c.probePeerStatuses()'))
const statusSource = 'mobile/controller/peer_status.go'
const statusFields = goStruct(statusSource, 'peerStatus')
const statusTypes = Array.from(statusFields.matchAll(/(\w+)\s+\x60json:"(\w+)"\x60/g), m => [m[1], m[2]])
assert.deepEqual(statusTypes, [
    ['string', 'peer_id'], ['string', 'state'], ['string', 'desktop_state'], ['string', 'control_mode'],
    ['string', 'app_version'], ['int64', 'updated_at'],
])
const statusDecoder = part(wire, 'fun Fields.peerStatus(', '\n    }')
assert(statusDecoder.includes('size(6)'))
assert.deepEqual(decodeKeys(statusDecoder), tags(statusFields))
for (const [type, key] of statusTypes) {
    assert(statusDecoder.includes((type === 'int64' ? 'number' : 'text') + '("' + key + '")'), key)
}
const statusReply = part(response, 'has("statuses") -> {', '\n            }')
const statusEnvelope = part(read(statusSource), 'func peerStatusesJSON(', '\n}')
assert.deepEqual(tags(statusEnvelope), ['ok', 'statuses', 'retryable'])
assert.match(statusEnvelope, /OK\s+bool\s+\x60json:"ok"\x60\s+Statuses\s+\[\]peerStatus\s+\x60json:"statuses"\x60\s+Retryable\s+bool\s+\x60json:"retryable"\x60/)
assert(statusReply.includes('size(3)') && statusReply.includes('records("statuses").map { it.peerStatus() }'))
assert(statusReply.includes('retryable = bool("retryable")'))
assert(callbacks.includes('(command === Management.ProbePeerStatuses) != (result.statuses != null)'))
assert(dispatch.get('"stats"').includes('return c.sessionStats()'))
const statsKeys = tags(goStruct('mobile/controller/media_control.go', 'sessionStatsResponse'))
const statsDecoder = part(wire, 'fun Fields.stats(', '\n    }')
assert.equal(statsKeys.length, 18)
assert.deepEqual(['ok', ...decodeKeys(statsDecoder)], statsKeys)
assert(statsDecoder.includes('size(18)') && response.includes('stats = this.stats()'))
for (const [cmd, fields] of Object.entries(mediaCommands)) {
    shape(cmd, fields)
    const method = methodName(cmd)
    assert.equal(dispatch.get(JSON.stringify(cmd))?.trim(), 'return c.' + method + '(fields)')
    const handler = part(media, 'func (c *Client) ' + method + '(', '\n}')
    assert(handler.includes('len(fields) == 0 || len(fields) > 2') && handler.includes('default:\n\t\t\treturn invalid'))
    assert.deepEqual(fieldCases(handler), fields, cmd + ' Go fields')
    const firstKey = fields[0]
    const reply = part(response, 'has("' + firstKey + '") -> {', '\n            }')
    assert(reply.includes('size(3)'))
    assert.deepEqual(['ok', ...decodeKeys(reply)], tags(handler), cmd + ' reply')
}

const displayGroup = Object.keys(displayCommands).map(key => JSON.stringify(key)).join(', ')
assert.equal(dispatch.get(displayGroup)?.trim(), 'return c.displayRequest(cmd, fields)')
const displayDispatch = branches(part(display, 'func (c *Client) displayRequest(', '\n}'))
assert.equal(displayDispatch.get('"set_display_enabled"')?.trim(), 'return c.setDisplayEnabled(fields)')
assert(displayDispatch.get('"set_super_screen"').includes('parseSuperScreen(fields)'))
assert(displayDispatch.get('"restore_display", "get_display_state"').includes('len(fields) != 0'))
for (const [cmd, fields] of Object.entries(displayCommands)) shape(cmd, fields)
const enabled = part(display, 'func (c *Client) setDisplayEnabled(', '\n}')
assert(enabled.includes('len(f) != 1') && enabled.includes('len(f) != 2'))
assert.deepEqual(Array.from(enabled.matchAll(/f\["(\w+)"\]/g), m => m[1]), displayCommands.set_display_enabled)
const superScreen = part(display, 'func parseSuperScreen(', '\n}')
assert.deepEqual(fieldCases(superScreen).sort(), [...displayCommands.set_super_screen].sort())
assert(superScreen.includes('len(sides) != 4') && superScreen.includes('f["dpi"] != nil'))
const displayTags = name => tags(goStruct('mobile/controller/display_control.go', name))
assert.deepEqual(encodeKeys(part(wire, 'fun setSuperScreen(', 'json("command" to "set_super_screen"')), displayTags('safeInsets'))
const displayDecoder = part(wire, 'fun Fields.displayState(', '\n    }')
const displayKeys = Array.from(displayDecoder.matchAll(/(?:bool|int|text|records|ints|obj)\("(\w+)"\)/g), m => m[1])
const expandedKeys = displayTags('displayState').filter(key => key !== 'event').flatMap(key => {
    if (key === 'modes') return [key, ...displayTags('displayMode')]
    if (key === 'mobile_safe_area') return [key, ...displayTags('safeInsets')]
    return [key]
})
assert.deepEqual(displayKeys, expandedKeys, 'Display snapshot and nested modes/insets')
assert(response.includes('display = displayState(event = false)') && display.includes('d.snapshot("display_state")'))
assert.match(wire, /if \(text\("event"\) == "display_state"\) return@run displayState\(event = true\)\s+val epoch = id\("epoch"\)/)
assert.match(callbacks, /state is DisplayStateSnapshot[^]*?mode == SessionMode\.CONTROL_DESKTOP[^]*?onDisplay\(this, state\)/)
assert(read('internal/clientcore/display.go').includes('c.setPhase("display_switching")') &&
    wire.includes('"display_switching"') && callbacks.includes('state.phase == "display_switching"'))
for (const [command, keys] of [['list_peers', ['ok', 'device_id', 'peers', 'pending_sas']], ['pair', ['ok', 'peer_id', 'sas']]]) {
    assert.deepEqual(tags(handlers.get(JSON.stringify(command))), keys, command + ' Go reply')
    for (const key of keys) assert(response.includes('"' + key + '"'), command + ' Kotlin reply ' + key)
}
const summary = part(read('mobile/controller/signal_builtin.go'), 'func (s *mobileStore) signalSummary()', '\n}')
assert(handlers.get('"get_signal_config"').includes('return s.signalSummary()'))
assert(summary.includes('{"ok": true, "signal": summary}') && response.includes('obj("signal")'))
assert.deepEqual(tags(summary), ['source', 'url', 'cert_pin', 'has_token'])
assert.deepEqual(decodeKeys(part(response, 'obj("signal")', 'has("peer_id")')), tags(summary))
const snapshot = tags(goStruct('mobile/controller/network.go', 'networkSnapshot'))
assert.deepEqual(snapshot, ['generation', 'interface', 'addresses'])
assert.deepEqual(encodeKeys(part(wire, 'fun setNetwork(', 'return json("command"')), snapshot)
const network = files.get(file('NetworkObserver'))
const networkTests = files.get(file('NetworkAndProbeTest', 'test'))
assert.match(network, /NetworkRequest\.Builder\(\)[^]*?TRANSPORT_WIFI[^]*?NET_CAPABILITY_NOT_VPN[^]*?NET_CAPABILITY_INTERNET/)
for (const marker of ['registerDefaultNetworkCallback(defaultCallback', 'registerNetworkCallback(request, wifiCallback',
    'unregisterNetworkCallback(defaultCallback)', 'unregisterNetworkCallback(wifiCallback)', 'wifi.remove(network)',
    'candidate.blocked', 'props.httpProxy != null', 'isBypassable', 'vpnBypassed = vpn',
    'manager.getLinkProperties(network) == properties', 'manager.boundNetworkForProcess == network']) {
    assert(network.includes(marker), marker)
}
assert.match(network, /active == network \|\| [^]*?vpnBypassed == true[^]*?isVpn\(it\)[^]*?bindProcessToNetwork\(network\)[^]*?check\(bound\)[^]*?factory.open/)
assert(networkTests.includes('vpnRequiresApprovedPhysicalWifi') && networkTests.includes('reason(blocked = null)') &&
    networkTests.includes('"vpn_locked"') && networkTests.includes('"cellular"'))
assert(network.includes('previous.copy(vpnBypassed = next.vpnBypassed)') &&
    network.includes('generations.incrementAndGet()'))
assert(network.includes('WireCodec.setNetwork(toNetworkConfig())'))
assert.match(network, /override fun close\(\) \{[^]*?delegate\.close\(\)[^]*?WireCodec\.status\(\)[^]*?state\.state == "closed"[^]*?check\(manager\.bindProcessToNetwork\(null\)\)/)
for (const k of ['ok', 'budget', 'error']) {
    assert(client.includes('"' + k + '"') && response.includes('"' + k + '"'))
}
assert.match(client, /success\s+= \x60\{"ok":true\}\x60/)
const peerKeys = tags(goStruct('internal/rendezvous/identity.go', 'PeerRecord'))
assert.deepEqual(peerKeys, ['device_id', 'pubkey', 'role', 'label', 'paired_at', 'revoked', 'revoked_epoch', 'last_lan_ip'])
assert.deepEqual(decodeKeys(part(wire, 'fun Fields.peer(', 'fun encodePeer(')), peerKeys, 'PeerRecord decoder')
assert.deepEqual(encodeKeys(part(wire, 'fun encodePeer(', '\n    }')), peerKeys, 'PeerRecord encoder')
const screen = files.get(file('MainActivity'))
const managementTests = files.get(file('ControllerClientTest', 'test'))
assert(screen.includes('if (response.retryable) retryProbe()') && managementTests.includes('assertTrue(response.retryable)'))
assert(screen.includes('path?.generation != updated?.generation') && screen.includes('updated.vpnBypassed'))
for (const code of ['pair_auth_failed', 'pair_tls_failed', 'pair_timeout', 'pair_code_invalid', 'pair_network_denied']) {
    assert(client.includes('"error":"' + code + '"') && screen.includes('"' + code + '" ->') &&
        managementTests.includes('"' + code + '"'), code)
}
for (const operation of ['ConfigureSignal', 'GetSignalConfig', 'ImportSignalConfig', 'ListPeers', 'ProbePeerStatuses',
    'UpsertPeer', 'RevokePeer', 'ConfirmPair', 'Pair']) {
    const method = operation[0].toLowerCase() + operation.slice(1)
    assert(screen.includes('Management.' + operation) && callbacks.includes('WireCodec.' + method + '(') &&
        managementTests.includes('Management.' + operation), operation + ' workbench and tests')
}
assert(screen.includes('Management.ClearDisplayMemory') && managementTests.includes('Management.ClearDisplayMemory') &&
    callbacks.includes('is ClearDisplayMemory -> WireCodec.setDisplayEnabled(false, peerId)'))
assert(screen.includes('PasswordVisualTransformation()') && screen.includes('FLAG_SECURE'))
assert(screen.includes('LocalSaveableStateRegistry provides null') && screen.includes('pendingSas'))
for (const [path, src] of files) {
    if (path.startsWith('app/src/main/') && path !== file('WireCodec')) {
        assert(!/WireCodec\s*\.\s*submit(?:TextCommit|TouchTap)\b/.test(src), path + ' uses a codec-only probe')
    }
}
assert(callbacks.includes('mode: SessionMode = SessionMode.READ_ONLY'))
assert(callbacks.includes('if (mode != SessionMode.READ_ONLY) return'))
assert(callbacks.includes('if (mode != SessionMode.CONTROL_DESKTOP || !connecting || current == null) return'))
assert(screen.includes('if (mode == SessionMode.CONTROL_DESKTOP) {') && screen.includes('viewer.control = null'))
assert(wire.includes('if (mode == SessionMode.READ_ONLY) return connect(peer)'))
assert(managementTests.includes('readOnlyNeverEnqueuesControl'))
const negative = files.get(file('ReadOnlyTest', 'androidTest'))
for (const probe of ['submitTouchTap', 'submitTextCommit']) {
    assert(negative.includes('WireCodec.' + probe + '('))
}
assert(negative.includes('assertEquals("read_only", WireCodec.decodeResponse(client.request(probe)).error)'))
assert(part(screen, 'if (mode == SessionMode.CONTROL_DESKTOP) {', 'client.start(').includes('ControlCoordinator('))
assert(!files.get(file('ActionBar')).includes('WireCodec.'))
assert(files.get(file('ViewerSurface')).includes('FrameTable(strictCapacity = true)'))
assert(callbacks.indexOf('WireCodec.setRenderCaps(') < callbacks.indexOf('WireCodec.connect(peer, mode)'))
for (const code of ['network_unavailable', 'native_unavailable', 'hardware_unavailable', 'retirement_failed',
    'invalid_config', 'invalid_video']) assert(screen.includes('"' + code + '" ->'), code)
for (const code of ['store_locked', 'secret_store_unavailable', 'peer_revoked', 'peer_unknown', 'signal_unavailable',
    'sas_unconfirmed', 'invalid_request', 'pair_failed', 'busy', 'closed', 'read_only', 'platform_unavailable']) {
    assert(client.includes('"error":"' + code + '"') && screen.includes('"' + code + '" ->'), code)
}
const audioEvents = ['OnAudioConfig(configJSON string)', 'OnAudioPacket(packet []byte)']
assert.deepEqual(part(events, 'type AudioEvents interface {', '\n}').split('\n').slice(1).map(s => s.trim()), audioEvents)
for (const signature of ['OnState(stateJSON string)', 'OnVideoConfig(configJSON string, budgetJSON string)',
    'OnVideoAU(packet []byte) int32', 'OnError(code string, message string)', ...audioEvents]) {
    assert(events.includes(signature))
    const fn = signature[0].toLowerCase() + signature.slice(1)
        .replaceAll(' string', ': String').replace(' []byte', ': ByteArray').replace(' int32', ': Int')
    assert(adapter.includes('override fun ' + fn) && callbacks.includes('override fun ' + fn), fn)
}
assert(events.includes('func (c *Client) SetAudioEvents(events AudioEvents)'))
assert(adapter.includes('import controller.AudioEvents') && adapter.includes('object : AudioEvents'))
assert.match(adapter, /client\.setAudioEvents\(audio\)[^]*?override fun close\(\)[^]*?client\.setAudioEvents\(null\)[^]*?client\.close\(\)/)
assert(files.get(file('ControllerBinding', 'unbound')).includes('val factory: NativeFactory? = null'))
const audio = files.get(file('AudioPlayer'))
const rtp = part(read('mobile/controller/ports.go'), 'func (p *videoPeer) readAudioRTP(', '\n}')
for (const method of ['onAudioConfig(configJSON)', 'onAudioPacket(packet)']) {
    assert(adapter.includes('events.' + method) && callbacks.includes('audio.' + method), method)
}
assert(rtp.includes('{"codec":"opus","sample_rate":48000,"channels":2,"frame_ms":20}'))
for (const field of ['codec', 'sample_rate', 'channels', 'frame_ms']) assert(audio.includes('config.get("' + field + '")'))
for (const marker of ['binary.BigEndian.PutUint16(frame[0:2], packet.SequenceNumber)',
    'binary.BigEndian.PutUint32(frame[2:6], packet.Timestamp)', 'copy(frame[6:], packet.Payload)', 'ae.OnAudioPacket(frame)']) {
    assert(rtp.includes(marker), marker)
}
assert.match(audio, /ByteOrder\.BIG_ENDIAN[^]*?header\.short\.toInt\(\) and 0xffff[^]*?header\.int\.toLong\(\) and 0xffff_ffffL[^]*?packet\.copyOfRange\(6, packet\.size\)/)
for (const marker of ['ByteBuffer.allocate(19).order(ByteOrder.LITTLE_ENDIAN)', '"OpusHead"', 'nanos(80_000_000L)',
    'MediaFormat.MIMETYPE_AUDIO_OPUS', 'AudioFormat.ENCODING_PCM_16BIT', 'AudioTrack.WRITE_NON_BLOCKING']) {
    assert(audio.includes(marker), marker)
}
assert(callbacks.includes('audio.close()'))
const store = part(secrets, 'type SecretStore interface {', '\n}').split('\n').slice(1).map(line => line.trim())
assert.deepEqual(store, ['Available() bool', 'Get(key string) ([]byte, error)',
    'Put(key string, value []byte) error', 'Delete(key string) error'])
assert(adapter.includes('import controller.SecretStore') && /object\s*:\s*SecretStore\b/.test(adapter))
for (const method of ['available(): Boolean', 'get(key: String): ByteArray?', 'put(key: String, value: ByteArray)',
    'delete(key: String)']) assert(adapter.includes('override fun ' + method), method)
assert(adapter.includes('KeyStoreAdapter(app, stateDir)') && !adapter.includes('Controller.newClient('),
    'Protected controller constructor')
const vault = files.get(file('KeyStoreAdapter'))
for (const marker of ['AndroidKeyStore', 'AES/GCM/NoPadding', 'setKeySize(256)', 'keystore_vault']) {
    assert(vault.includes(marker), marker)
}
for (const [go, kotlin] of [
    ['func NewClientWithSecrets(stateDir string, secrets SecretStore, events Events) (*Client, error)',
        'Controller.newClientWithSecrets(stateDir, secretStore, proxy)'],
    ['Request(requestJSON string) string', 'client.request(requestJSON)'],
    ['SetForeground(active bool) error', 'client.setForeground(active)'],
    ['Close() error', 'client.close()'],
    ['SendViewerFrame(frame []byte) error', 'client.sendViewerFrame(frame)']
]) assert((client + sink).includes(go) && adapter.includes(kotlin), go)
assert.match(callbacks, /override fun onVideoAU\(packet: ByteArray\): Int \{\s*val arrivalNs = clock\(\)\s*val owned = packet\.copyOf\(\)/)
console.log('Go schemas, 29 request commands, isolated S1 probes, network, signal, peer, status and pairing replies, NewClientWithSecrets, SecretStore and binding methods passed.')
console.log('Media preferences, telemetry, Opus BE packets, AudioEvents, Super Screen commands and display snapshots passed.')

const header = read('internal/viewerwire/header.go')
const au = read('internal/viewerwire/au.go')
const kinds = Array.from(part(header, 'KindHello Kind = iota + 1', '\n)').matchAll(/\bKind\w+\b/g), m => m[0])
const corpus = JSON.parse(read('testdata/viewer-pipe-v2-golden.json'))
for (const [go, name, value, key] of [
    ['KindVideoAU2', 'KIND_VIDEO_AU2', 31, 'videoAU2'],
    ['KindConfigAck', 'KIND_CONFIG_ACK', 32, 'configAck'],
    ['KindPresent2', 'KIND_PRESENT2', 33, 'present2']
]) {
    assert.equal(kinds.indexOf(go) + 1, value, go)
    assert.equal(corpus.messageIds[key], value)
    assert(wire.includes('const val ' + name + ' = ' + value))
    assert(value === 31 ? au.includes('uint16(' + go + ')') : sink.includes('case viewerwire.' + go + ':'))
}
for (const [go, name, value] of [
    ['KindClearInput', 'KIND_CLEAR_INPUT', 5], ['KindPresent3', 'KIND_PRESENT3', 37],
    ['KindMappedPointer', 'KIND_MAPPED_POINTER', 56], ['KindInputEvent2', 'KIND_INPUT_EVENT2', 60],
]) {
    if (value < 42) assert.equal(kinds.indexOf(go) + 1, value)
    else assert.match(header, new RegExp(go + '\\s+Kind = ' + value + '\\b'))
    assert(wire.includes('const val ' + name + ' = ' + value) && wire.includes('frame(' + name + ','))
    assert(sink.includes('case viewerwire.' + go + ':'))
}
const ids = tags(goStruct('internal/viewerwire/presentation_v3.go', 'PresentationID'))
assert.equal(ids.length, 8)
const idFields = part(wire, 'fun PresentationId.fields()', 'fun present3Frame(')
assert.deepEqual(encodeKeys(idFields), ids)
for (const id of ids) assert(idFields.includes('"' + id + '" to ' + id + '.toString()'))
assert(wire.includes('encodePresent(value.receipt)') && wire.includes('receipt.seq == id.auSeq'))
for (const [go, start, end] of [
    ['MappedPointer', 'fun mappedPointerFrame(', 'fun inputEvent2Frame('],
    ['InputEvent2', 'fun inputEvent2Frame(', 'fun clearInputFrame('],
]) {
    const fields = part(wire, start, end)
    assert(fields.includes('*id.fields()'))
    assert.deepEqual(encodeKeys(fields), tags(goStruct('internal/viewerwire/input_v3.go', go)))
}
assert(wire.includes('frame(KIND_CLEAR_INPUT, "{}")'))
for (const event of ['control_state', 'frame_geometry', 'source_state', 'foreground_challenge', 'foreground_verified', 'text_state']) {
    assert(events.includes('"' + event + '"') && wire.includes('"' + event + '"'))
}
assert(header.includes('HeaderSize = 8') && au.includes('AU2HeaderSize = 48'))
assert(wire.includes('HEADER_SIZE = 8') && wire.includes('AU2_HEADER_SIZE = 48'))
assert(read('internal/media/types.go').includes('MaxAU = 4 << 20') && wire.includes('MAX_AU = 4 * 1024 * 1024'))
assert.match(read('internal/viewerwire/limits.go'), /MaxJSON\s+= 65536/)
assert(wire.includes('MAX_JSON = 65536'))
for (const [size, index, field] of [[32, 0, 'getInt(0) == packet.size - HEADER_SIZE'],
    [16, 4, 'getShort(4).toInt() == KIND_VIDEO_AU2'], [16, 6, 'getShort(6).toInt() == 0']]) {
    assert(header.includes('binary.LittleEndian.Uint' + size + '(b[' + (index || '') + ':])'))
    assert(wire.includes('h.' + field))
}
assert(wire.includes('ByteBuffer.wrap(packet).order(ByteOrder.LITTLE_ENDIAN)'))
assert(wire.includes('ByteBuffer.wrap(packet, HEADER_SIZE, AU2_HEADER_SIZE).slice().order(ByteOrder.LITTLE_ENDIAN)'))
assert(wire.includes('val start = HEADER_SIZE + AU2_HEADER_SIZE') && wire.includes('packet.copyOfRange(start, packet.size)'))
assert(wire.includes('.putInt(body.size).putShort(kind.toShort()).putShort(0).put(body)'))
assert(au.includes('le := binary.LittleEndian') && au.includes('b := packet[HeaderSize:]'))
for (const [go, kotlin, size, offset] of [
    ['Epoch', 'epoch', 64, 0], ['ConfigID', 'configId', 32, 8], ['flags', 'flags', 32, 12],
    ['Seq', 'seq', 64, 16], ['RawRTP90k', 'rawRtp90k', 32, 24], ['reserved', '', 32, 28],
    ['ReceivedNS', 'receivedNs', 64, 32], ['CaptureNS', 'captureNs', 64, 40]
]) {
    const source = 'le.Uint' + size + '(' + (offset ? 'b[' + offset + ':]' : 'b') + ')'
    const prefix = go === 'flags' ? 'flags := ' : !kotlin ? '' : go + ': '
    assert(au.replace(/\s+/g, ' ').includes(prefix + (go.endsWith('NS') ? 'int64(' : '') + source + (!kotlin ? ' != 0' : '')), go)
    const getter = size === 64 ? 'getLong' : 'getInt'
    assert(wire.includes((kotlin ? 'val ' + kotlin + ' = ' : '') + 'b.' + getter + '(' + offset + ')' + (kotlin ? '' : ' == 0')), kotlin)
}
assert.match(au, /flagTagged\s+= 1\s+flagIDR\s+= 2/)
assert(wire.includes('flags in 0..3') && wire.includes('flags and 1 != 0, flags and 2 != 0'))
const hex = text => Array.from(text.matchAll(/"([0-9a-f]{8,})"/g), m => m[1]).join('')
const vector = hex(part(read('internal/viewerwire/golden_test.go'), 'const want =', 'wire, err := EncodeAU2'))
const wireTests = files.get(file('WireCodecTest', 'test'))
assert.equal(hex(part(wireTests, 'val mobile =', ').chunked(2)')), vector)
const sample = Buffer.from(vector, 'hex')
assert.equal(sample.readUInt32LE(0), sample.length - 8)
assert.equal(sample.readUInt16LE(4), 31)
assert.equal(sample.readBigUInt64LE(8), 0x0807060504030201n)
assert.equal(sample.readUInt32LE(16), 0x0c0b0a09)
assert.equal(sample.readUInt32LE(20), 3)
assert.equal(sample.readBigUInt64LE(24), 0x1817161514131211n)
assert.equal(sample.readUInt32LE(32), 0x1c1b1a19)
assert.equal(sample.readUInt32LE(36), 0)
assert.equal(sample.readBigInt64LE(40), 0x2827262524232221n)
assert.equal(sample.readBigInt64LE(48), -2n)
assert.equal(sample.subarray(56).toString('hex'), '000000016580')
for (const item of Object.values(corpus.cases)) {
    const bytes = Buffer.from(item.wireBase64, 'base64')
    assert.equal(bytes.readUInt16LE(4), item.type)
    assert.equal(bytes.readUInt16LE(6), 0)
    assert.equal(bytes.readUInt32LE(0), bytes.length - 8)
    if (item.type !== 31) assert.equal(bytes.subarray(8).toString('utf8'), item.json)
    const i = [30, 32, 33].indexOf(item.type)
    if (i >= 0) assert.deepEqual(Object.keys(JSON.parse(item.json)), tags(records[i][1]))
}
console.log('Go and Kotlin LE header, kinds 5/31/32/33/37/56/60, all AU2 offsets/flags, exact mobile hex and viewer fixture envelopes passed.')

const test = files.get(file('ViewportGeometryTest', 'test'))
const fixture = 'testdata/viewport-geometry-golden.json'
assert(app.includes('rootProject.file("../../' + fixture + '")'))
assert(test.includes('System.getProperty("viewportGolden")') && app.includes('systemProperty("viewportGolden"'))
assert(test.includes('../../../../../../' + fixture))
assert.equal(resolve(root, 'app/src/test/java', '../../../../../../' + fixture), resolve(repo, fixture))
assert(test.includes('0 until cases.length()') && test.includes('0 until samples.length()'))
assert(test.includes('getString("revision").toULong()') && test.includes('viewport.map('))
assert(test.includes('sample.isNull("expected")') && test.includes('expected, mapped'))
assert(app.includes('viewer-pipe-v2-golden.json') && wireTests.includes('System.getProperty("viewerGolden")'))
const cases = JSON.parse(read(fixture))
assert(cases.length >= 4)
let count = 0
for (const group of cases) {
    const inside = (point, rect) => point.every((p, i) => p >= rect[i] && p < rect[i] + rect[i + 2])
    const { source: s, dest: d, visible, holes = [] } = group
    assert(group.samples.length)
    for (const { point, revision, expected } of group.samples) {
        let mapped = null
        if (BigInt(revision) > 0n && BigInt(revision) === BigInt(group.revision) &&
            inside(point, d) && !holes.some(h => inside(point, h))) {
            mapped = point.map((p, i) => {
                const max = d[i + 2] - 1
                return s[i] + (max ? Math.round(Math.min(p - d[i], max) * (s[i + 2] - 1) / max) : 0)
            })
            assert(inside(mapped, visible))
        }
        assert.deepEqual(mapped, expected, group.name + ' ' + point)
        count++
    }
}
console.log('Independent Fit reference passed', count, 'points in', cases.length, 'groups. JVM fixture references checked.')
const textPolicy = read('internal/inputwire/text.go')
const editor = files.get(file('LocalEditor'))
let intervals = 0
for (const name of ['prepend', 'indicLinker', 'indicConsonant', 'spacingExclusions', 'pictographic']) {
    const original = part(textPolicy, 'var ' + name + ' = runeRanges{', '\n}')
    const native = part(editor, 'private val ' + name + ' = arrayOf(', '\n    )')
    const words = src => Array.from(src.matchAll(/0x[0-9a-f]+/gi), m => Number(m[0]))
    assert.deepEqual(words(native), words(original), name + ' Unicode intervals')
    intervals += words(original).length / 2
}
assert(read('internal/hid/usage.go').includes('KeyboardPage = 0x07'))
assert(files.get(file('KeyboardMapper')).includes('KEYBOARD_PAGE = 0x07'))
console.log('Keyboard page and', intervals, 'supplemental Unicode intervals matched Go.')

// Android's two connection buttons must stay distinct, including after a local pause.
const source = name => files.get(file(name))
const coordinator = source('ControlCoordinator')
const viewer = source('ViewerSurface')
const prefs = source('DesktopSession')
const chrome = source('SessionChrome')
const shortcuts = source('ShortcutBar')
const keyboard = source('KeyboardDrawer')
const policy = source('ForegroundOwner')
const gesture = source('TouchMapper')
const layout = source('ViewportGeometry')
assert(!/SYSTEM_ALERT_WINDOW|TYPE_APPLICATION_OVERLAY|ClipboardManager/.test([...files]
    .filter(([name]) => name.startsWith('app/src/main/')).map(([, text]) => text).join('\n')))
assert.match(source('ActionBar'), /connect\(SessionMode\.CONTROL_DESKTOP\)[^]*?"进入桌面"[^]*?connect\(SessionMode\.READ_ONLY\)[^]*?"仅观看"/)
const home = source('DeviceHome')
assert(screen.includes('DeviceHome(') && home.includes('PeerActions(') && !(screen + home).includes('selectedMode'))
assert(prefs.includes('smallestWidth >= 600') && prefs.includes('owner == null') &&
    prefs.includes('"$peer.floating", true') && prefs.includes('"$peer.onLeft", false'))
assert.match(part(screen, 'override fun onConfigurationChanged', 'override fun onDestroy'), /foreground\.refresh\(\).*viewer\.fenceLayout\(\)/)
assert(policy.includes('!activity.isInPictureInPictureMode') && policy.includes('!activity.isInMultiWindowMode') &&
    policy.includes('if (!hasFocus) deny()') && policy.includes('Intent.ACTION_SCREEN_OFF'))
assert.equal(coordinator.split('port.sendClearInput()').length, 2)
assert(part(coordinator, 'fun revoke()', 'private fun stop(').includes('port.sendClearInput()'))
assert(part(coordinator, 'private fun pause(', 'fun cancel()').includes('port.pauseInput()'))
assert(!part(callbacks, 'override fun pauseInput()', 'override fun sendClearInput()').includes('clearInputFrame'))
assert.match(coordinator, /!blocked && !pinching && phase == "active"[^]*?gate\.mayAct/)
assert(viewer.includes('frame.arrivalNs < request.earliestNs') && viewer.includes('request.geometry.localClip') &&
    viewer.includes('video.getLocalVisibleRect(local)') && viewer.includes('setSecure(true)'))
assert(layout.includes('coerceIn(1.0, 4.0)') && layout.includes('intersect(raster, layout.canvas)'))
assert(gesture.includes('Kind.PINCH') && gesture.includes('Kind.WHEEL') && gesture.includes('InputMode.DIRECT'))
assert.match(viewer, /mouse\.route\(event\)[^]*?filterNot \{ mouse\.owns[^]*?owner\.touch\(action, fingers/)
assert(source('FloatingMouse').includes('host.removeCallbacks(tick)'))
assert(wire.includes('kind == "wheel" && code == 0 && !down && (wheelX != 0 || wheelY != 0)'))
assert(wire.includes('"x" to wheelX, "y" to wheelY') && callbacks.includes('if (value.kind == "key")'))
assert.match(part(coordinator, 'internal fun scroll(', 'fun touch('), /current\(\) \?: return[^]*?coerceIn\(-480, 480\)[^]*?port\.sendWheel/)
assert.deepEqual(Array.from(shortcuts.matchAll(/ShortcutItem\((CAPS|"[^"]+"), "([^"]+)"/g),
    ([, key, label]) => [key === 'CAPS' ? 'Caps Lock' : JSON.parse(key), label]), [
    ['Caps Lock', '大小写锁定'], ['Ctrl+C', '复制'], ['Ctrl+V', '粘贴'], ['Ctrl+X', '剪切'],
    ['Ctrl+A', '全选'], ['Ctrl+Z', '撤销'], ['Ctrl+S', '保存'], ['Win', '开始'],
    ['Win+D', '显示桌面'], ['Win+Tab', '切换窗口'], ['Win+Shift+S', '截图'], ['Alt+Tab', '切换应用'],
])
assert(shortcuts.includes('KeyboardMapper.safeChord(keys)') && shortcuts.includes('keys.asReversed()'))
const actions = part(shortcuts, 'enum class SystemAction(', '\n}')
assert.deepEqual(Array.from(actions.matchAll(/\("([^"]+)", "([^"]+)"\)/g), m => [m[1], m[2]]), [
    ['显示桌面', 'Win+D'], ['任务视图', 'Win+Tab'], ['切换应用', 'Alt+Tab'],
    ['区域截图', 'Win+Shift+S'], ['锁定电脑', 'Win+L'],
])
assert(chrome.includes('系统快捷操作') && chrome.includes('确定锁定被控电脑？锁定后移动端控制将暂停。') &&
    chrome.includes('owner::confirmLock') && chrome.includes('owner::cancelLock'))
assert.match(part(coordinator, 'fun confirmLock(', '\n    }'),
    /if \(!confirmingLock\) return[^]*?current\(systemAction = true\)[^]*?SystemAction\.LOCK, lockConfirmed = true/)
for (const label of ['输入法', '快捷键', '电脑键盘', '组合键模式', 'EditorBar(', 'owner.clearModifiers()']) {
    assert(keyboard.includes(label), label)
}
for (const label of ['操作', '键盘', 'Win+D', 'Win+Tab', '退出远控', '旋转屏幕', '仅观看', '重置缩放',
    '常驻显示网络状态', '鼠标指针', '屏触控', '显示悬浮鼠标键', '操控指南', 'VPN 绕行']) assert(chrome.includes(label), label)
assert(viewer.includes('stats.presented(frame,') && source('FrameTable').includes('slot.frame.decodedNs = nowNs'))
assert(source('SessionStats').includes('val network: SessionNetworkStats? = null'))
console.log('Desktop entry, local pause, wheel, pinch, secure controls, keyboard cards and network HUD contracts passed.')

// A live cap is a partial preference update. Only a zero budget should end a session.
const thermal = part(screen, 'ThermalBudget(applicationContext)', 'NetworkObserver(applicationContext)')
assert.match(thermal, /\b0\s*->\s*disconnect\s*\(/)
assert.equal(thermal.match(/\bdisconnect\s*\(/g)?.length, 1, 'Thermal disconnect outside zero budget')
assert.match(thermal, /\b30\s*->[^]*?setMediaPrefs\(\s*maxFps\s*=\s*30\s*\)/)
assert.match(thermal, /\b60\s*->[^]*?selectFps\([^)]*selectedFps/)
assert.match(prefs, /setMediaPrefs\(\s*maxFps\s*=\s*ThermalBudget\.mediaCap\(/)
assert.match(chrome, /LaunchedEffect\(session\)[^]*?pollStats\(\)\s*delay\(1_?000\)/)
assert(chrome.includes('session.throttled') && chrome.includes('trafficPerMinute('))

// Capability negotiation is distinct from a confirmed request to change the desktop.
const startSession = part(callbacks, 'fun start(', 'WireCodec.connect(')
assert.match(startSession, /mode\s*==\s*SessionMode\.CONTROL_DESKTOP[^]*?WireCodec\.setDisplayEnabled\([^)]*displayEnabled/)
assert.doesNotMatch(startSession, /setSuperScreen\s*\(/)
assert.match(prefs, /getBoolean\("\$peer\.displayEnabled",\s*false\)/)
const panel = source('SuperScreenPanel')
assert(chrome.includes('SuperScreenConfirmation(') && chrome.includes('ObserveScreen(') && chrome.includes('SuperScreenPanel('))
for (const label of ['记住此设备设置', '自动恢复物理屏幕', 'SudoVDA', '避开挖孔', '退出超级屏']) assert(panel.includes(label), label)
assert.match(panel, /!state\.superScreenActive\s*&&\s*!confirming\)\s*return/)
assert.match(panel, /rememberDevice\s+by\s+remember\([^)]*\)\s*\{\s*mutableStateOf\(false\)/)
assert.match(panel, /state\.apply\([^)]*rememberDevice\)/)
assert.match(panel, /avoid:\s*Boolean\s*=\s*false/)
assert.match(panel, /!avoid\s*->\s*null/)
assert.match(panel, /rootWindowInsets\?\.displayCutout[^]*?safeInsetLeft[^]*?safeInsetTop[^]*?safeInsetRight[^]*?safeInsetBottom/)
assert.match(panel, /LaunchedEffect\([^)]*orientation[^]*?delay\(\d+\)\s*state\.layout\(/)
const follow = part(panel, 'fun followIfNeeded(', 'fun enter(')
assert(follow.includes('!current.superScreenActive') && follow.includes('!current.sudovdaInstalled'))
assert.match(follow, /!confirmed\s*&&\s*!current\.remembered/)
assert.match(follow, /orientation\s*!=\s*"follow"[^]*?lastLayout[^]*?apply\(/)
const transition = part(coordinator, 'fun switchDisplay(', 'fun event(')
assert.match(coordinator, /event\.phase\s*==\s*"display_switching"[^]*?switchDisplay\(\)/)
for (const step of ['pause(false)', 'gate.revoke()', 'geometry.clear()', 'waitingForConfig=true']) {
    assert(transition.replace(/\s+/g, '').includes(step), step)
}
assert.match(part(coordinator, 'fun ready(', 'fun current('), /!displayPending[^]*?phase\s*==\s*"active"[^]*?gate\.mayAct/)
assert(screen.includes('viewer.beginDisplaySwitch()') && prefs.includes('displayPending('))

// Input stays fenced in the local editor and persisted combos pass the same whitelist as new ones.
const shortcutEditor = source('ShortcutEditor')
assert(screen.includes('ShortcutOverlay(') && prefs.includes('!shortcutEditor.editing'))
for (const action of ['Edit', 'Delete', 'Restore']) assert(keyboard.includes('ShortcutModal.' + action), action)
assert.match(shortcutEditor, /filesDir,\s*"shortcuts\.json"/)
assert(shortcutEditor.includes('ShortcutCatalog.load(') && shortcutEditor.includes('.save(file)'))
assert.match(shortcuts, /keys\.size\s+in\s+1\.\.4/)
assert.match(shortcuts, /codePointCount\([^)]*\)\s*<=\s*5/)
const safeChord = part(source('KeyboardMapper'), 'fun safeChord(', 'fun usage(')
assert.match(safeChord, /!\(\s*ctrl\s*&&\s*alt\s*&&\s*0x4c\s+in\s+keys/)
for (const lock of ['0x39', '0x47', '0x53']) assert(safeChord.includes(lock), lock + ' lock key')
const custom = part(shortcuts, 'fun custom(', 'fun decode(')
assert(custom.includes('ShortcutBar.chordError(') && custom.includes('validName('))
assert.match(part(shortcuts, 'fun decode(', 'fun load('), /custom\(combo\.split\(/)
for (const operation of ['encodeToByteArray', 'decodeToString']) {
    assert.match(shortcuts, new RegExp(operation + '\\(\\s*throwOnInvalidSequence\\s*=\\s*true'))
}
console.log('Live thermal caps, display opt-in, rotation, cutout handling, input pause and shortcut storage contracts passed.')
console.log('Static checks only. No Kotlin, Gradle, native or device tests executed by this script.')
