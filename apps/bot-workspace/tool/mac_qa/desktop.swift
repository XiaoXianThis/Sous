// Native macOS GUI driver for the packaged bot-workspace desktop app.
//
// Drives the real .app through AXUIElement plus real CGEvent input. It never
// reads application state, the SQLite database, OMP transcripts or logs.
// Invoke through ./desktop (see that wrapper for the build/output path).
//
// Flutter 3.47.1 constraints:
//   * External AX clients must set AXEnhancedUserInterface on the app element
//     before semantics are published (flutter/flutter#196631).
//   * Editable AXTextField drops label/hint on macOS (flutter/flutter#197101),
//     so text fields use their visible ordinal (top-to-bottom, then x).
//   * SelectableText message bubbles ARE exposed as AXTextField/AXTextArea;
//     only the composer itself is excluded when observing chat messages.

import Foundation
import AppKit
import ApplicationServices
import CoreGraphics
import Darwin

let kUsage: Int32 = 2
let kPermission: Int32 = 3
let kTimeout: Int32 = 4
let kVerify: Int32 = 5

// MARK: - Options

struct Options {
    var command: String = ""
    var app: String? = ProcessInfo.processInfo.environment["MAC_QA_APP"]
    var pid: Int32? = {
        if let s = ProcessInfo.processInfo.environment["MAC_QA_PID"], let n = Int32(s) { return n }
        return nil
    }()
    var timeout: Double = 30
    var json = false
    var grantTCC = false
    var scroll = false
    var selector: String?
    var field: Int?
    var value: String?
    var text: String?
    var marker: String?
    var path: String?
    var button: String?

    static func parse(_ argv: [String]) -> Options {
        var o = Options()
        var i = 1
        while i < argv.count {
            let raw = argv[i]
            if !raw.hasPrefix("--") {
                if o.command.isEmpty { o.command = raw }
                i += 1; continue
            }
            let eq = raw.range(of: "=")
            let key = eq.map { String(raw[raw.startIndex..<$0.lowerBound]) } ?? raw
            let inline: String? = eq.map { String(raw[$0.upperBound...]) }
            func nextValue() -> String {
                if let v = inline { return v }
                if i + 1 < argv.count { i += 1; return argv[i] }
                return ""
            }
            switch key {
            case "--app": o.app = nextValue()
            case "--pid": o.pid = Int32(nextValue())
            case "--timeout": o.timeout = Double(nextValue()) ?? 30
            case "--selector": o.selector = nextValue()
            case "--field": o.field = Int(nextValue())
            case "--value": o.value = nextValue()
            case "--text": o.text = nextValue()
            case "--marker": o.marker = nextValue()
            case "--path": o.path = nextValue()
            case "--button": o.button = nextValue()
            case "--json": o.json = true
            case "--grant-tcc": o.grantTCC = true
            case "--scroll": o.scroll = true
            case "--help", "-h": o.command = "help"
            default: break
            }
            i += 1
        }
        return o
    }
}

// MARK: - Output

func emit(_ dict: [String: Any], _ o: Options) {
    if o.json {
        if let d = try? JSONSerialization.data(withJSONObject: dict, options: [.sortedKeys]),
           let s = String(data: d, encoding: .utf8) { print(s) }
    } else {
        for k in dict.keys.sorted() {
            let v = dict[k]!
            let text: String
            if let s = v as? String { text = s }
            else if let n = v as? NSNumber { text = n.stringValue }
            else if let a = v as? [String] { text = a.joined(separator: ",") }
            else { text = "\(v)" }
            print("\(k)=\(text)")
        }
    }
}

func fail(_ code: Int32, _ message: String, _ o: Options, _ extra: [String: Any] = [:]) -> Never {
    var d = extra
    d["ok"] = false
    d["error"] = message
    emit(d, o)
    FileHandle.standardError.write(Data("desktop: \(message)\n".utf8))
    exit(code)
}

func usage(_ o: Options) -> Never {
    print("""
    desktop <command> [flags]

      preflight [--grant-tcc] [--app PATH] [--pid N]
      wait --selector TEXT | --field N [--timeout SEC] [--scroll]
      click --selector TEXT | --field N [--timeout SEC]
      fill --field N --value TEXT [--timeout SEC]
      send --text TEXT [--marker MARK] [--timeout SEC]
      choose-directory --path ABS [--button TEXT] [--timeout SEC]

    Common: --pid N --app PATH --json --timeout SEC
    Env: MAC_QA_APP, MAC_QA_PID, MAC_QA_DRIVER_BIN
    """)
    exit(o.command == "help" ? 0 : kUsage)
}

// MARK: - AX primitives

func axValue(_ el: AXUIElement, _ attr: String) -> Any? {
    var v: CFTypeRef?
    guard AXUIElementCopyAttributeValue(el, attr as CFString, &v) == .success else { return nil }
    return v
}

func axString(_ el: AXUIElement, _ attr: String) -> String? {
    guard let s = axValue(el, attr) as? String, !s.isEmpty else { return nil }
    return s
}

func axBool(_ el: AXUIElement, _ attr: String) -> Bool? {
    if let b = axValue(el, attr) as? Bool { return b }
    if let n = axValue(el, attr) as? NSNumber { return n.boolValue }
    return nil
}

func axChildren(_ el: AXUIElement) -> [AXUIElement] {
    (axValue(el, kAXChildrenAttribute as String) as? [AXUIElement]) ?? []
}

func axFrame(_ el: AXUIElement) -> CGRect? {
    guard let pv = axValue(el, kAXPositionAttribute as String) as? AXValue,
          let sv = axValue(el, kAXSizeAttribute as String) as? AXValue else { return nil }
    var p = CGPoint.zero, s = CGSize.zero
    guard AXValueGetValue(pv, .cgPoint, &p), AXValueGetValue(sv, .cgSize, &s) else { return nil }
    return CGRect(origin: p, size: s)
}

func axActions(_ el: AXUIElement) -> [String] {
    var raw: CFArray?
    guard AXUIElementCopyActionNames(el, &raw) == .success else { return [] }
    return (raw as? [String]) ?? []
}

struct AXNode {
    let element: AXUIElement
    let role: String
    let subrole: String?
    let title: String?
    let desc: String?
    let value: String?
    let enabled: Bool
    let frame: CGRect?
    let actions: [String]

    var searchText: String { [title, desc, value].compactMap { $0 }.joined(separator: "\n") }

    var dictionary: [String: Any] {
        var d: [String: Any] = ["role": role, "actions": actions, "enabled": enabled]
        if let subrole { d["subrole"] = subrole }
        if let title { d["title"] = title }
        if let desc { d["description"] = desc }
        if let value { d["value"] = value }
        if let frame { d["frame"] = [frame.origin.x, frame.origin.y, frame.width, frame.height] }
        return d
    }
}

func collect(_ root: AXUIElement, maxDepth: Int, maxNodes: Int = 4000) -> [AXNode] {
    var out: [AXNode] = []
    func walk(_ el: AXUIElement, _ depth: Int) {
        if out.count >= maxNodes || depth > maxDepth { return }
        let role = axString(el, kAXRoleAttribute as String) ?? ""
        if role == "AXMenuBar" { return }
        out.append(AXNode(element: el, role: role,
                          subrole: axString(el, kAXSubroleAttribute as String),
                          title: axString(el, kAXTitleAttribute as String),
                          desc: axString(el, kAXDescriptionAttribute as String),
                          value: axString(el, kAXValueAttribute as String),
                          enabled: axBool(el, kAXEnabledAttribute as String) ?? true,
                          frame: axFrame(el), actions: axActions(el)))
        for child in axChildren(el) { walk(child, depth + 1) }
    }
    walk(root, 0)
    return out
}

func containsText(_ haystack: String, _ needle: String) -> Bool {
    !needle.isEmpty && haystack.range(of: needle, options: [.caseInsensitive]) != nil
}

func sameUI(_ a: AXNode, _ b: AXNode) -> Bool {
    if CFEqual(a.element, b.element) { return true }
    guard let x = a.frame, let y = b.frame else { return false }
    return abs(x.origin.x - y.origin.x) < 3 && abs(x.origin.y - y.origin.y) < 3
        && abs(x.width - y.width) < 3 && abs(x.height - y.height) < 3
}

// MARK: - App resolution and foreground

func executablePath(for supplied: String) -> String {
    var isDir: ObjCBool = false
    if FileManager.default.fileExists(atPath: supplied, isDirectory: &isDir),
       isDir.boolValue, supplied.hasSuffix(".app") {
        let plist = (supplied as NSString).appendingPathComponent("Contents/Info.plist")
        if let d = NSDictionary(contentsOfFile: plist), let exec = d["CFBundleExecutable"] as? String {
            return (supplied as NSString).appendingPathComponent("Contents/MacOS/\(exec)")
        }
    }
    return (supplied as NSString).standardizingPath
}

func matchedPID(for app: String) -> Int32? {
    let target = executablePath(for: app)
    for a in NSWorkspace.shared.runningApplications {
        let exe = a.executableURL?.standardizedFileURL.path ?? ""
        let bundle = a.bundleURL?.standardizedFileURL.path ?? ""
        if exe == target || bundle == (app as NSString).standardizingPath || bundle == target {
            return a.processIdentifier
        }
    }
    return nil
}

func appElement(_ o: Options) -> (AXUIElement, Int32) {
    var pid = o.pid
    if pid == nil, let app = o.app { pid = matchedPID(for: app) }
    guard let p = pid else {
        fail(kUsage, "no running app: pass --pid N or --app PATH", o)
    }
    let el = AXUIElementCreateApplication(p)
    AXUIElementSetAttributeValue(el, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
    AXUIElementSetAttributeValue(el, "AXManualAccessibility" as CFString, kCFBooleanTrue)
    Thread.sleep(forTimeInterval: 0.4)
    return (el, p)
}

func appWindows(_ app: AXUIElement) -> [AXUIElement] {
    (axValue(app, kAXWindowsAttribute as String) as? [AXUIElement]) ?? []
}

func ensureFrontmost(_ app: AXUIElement, _ pid: Int32, _ o: Options) {
    if let ra = NSRunningApplication(processIdentifier: pid) {
        ra.activate(options: .activateIgnoringOtherApps)
    }
    AXUIElementSetAttributeValue(app, kAXFrontmostAttribute as CFString, kCFBooleanTrue)
    if let w = appWindows(app).first {
        if axBool(w, kAXMinimizedAttribute as String) == true {
            AXUIElementSetAttributeValue(w, kAXMinimizedAttribute as CFString, kCFBooleanFalse)
        }
        AXUIElementPerformAction(w, kAXRaiseAction as CFString)
    }
    let deadline = Date().addingTimeInterval(min(o.timeout, 8))
    while Date() < deadline {
        let visible = appWindows(app).contains { w in
            guard let f = axFrame(w), f.width > 100, f.height > 100 else { return false }
            return axBool(w, kAXMinimizedAttribute as String) != true
        }
        if visible && NSWorkspace.shared.frontmostApplication?.processIdentifier == pid { return }
        Thread.sleep(forTimeInterval: 0.1)
    }
    fail(kVerify, "app pid \(pid) is not a visible foreground window; GUI input was NOT sent",
         o, ["code": "MAC_QA_NOT_FRONTMOST", "pid": pid])
}

// MARK: - Real input (CGEvent)

let kVKCommand: CGKeyCode = 0x37
let kVKShift: CGKeyCode = 0x38
let kVKANSIA: CGKeyCode = 0x00
let kVKANSIG: CGKeyCode = 0x05
let kVKReturn: CGKeyCode = 0x24

func postKey(_ code: CGKeyCode, _ flags: CGEventFlags, _ down: Bool) {
    guard let e = CGEvent(keyboardEventSource: nil, virtualKey: code, keyDown: down) else { return }
    e.flags = flags
    e.post(tap: .cghidEventTap)
}

func chord(_ codes: [CGKeyCode], _ flags: CGEventFlags) {
    for c in codes { postKey(c, flags, true) }
    for c in codes.reversed() { postKey(c, flags, false) }
}

func clickPoint(_ p: CGPoint) {
    CGEvent(mouseEventSource: nil, mouseType: .leftMouseDown, mouseCursorPosition: p, mouseButton: .left)?
        .post(tap: .cghidEventTap)
    CGEvent(mouseEventSource: nil, mouseType: .leftMouseUp, mouseCursorPosition: p, mouseButton: .left)?
        .post(tap: .cghidEventTap)
}

func typeText(_ text: String) {
    let units = Array(text.utf16)
    var i = 0
    while i < units.count {
        let n = min(24, units.count - i)
        let chunk = Array(units[i..<(i + n)])
        guard let down = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: true),
              let up = CGEvent(keyboardEventSource: nil, virtualKey: 0, keyDown: false) else { return }
        chunk.withUnsafeBufferPointer { buf in
            down.keyboardSetUnicodeString(stringLength: n, unicodeString: buf.baseAddress!)
            up.keyboardSetUnicodeString(stringLength: n, unicodeString: buf.baseAddress!)
        }
        down.post(tap: .cghidEventTap)
        up.post(tap: .cghidEventTap)
        i += n
    }
}

// MARK: - Literal selectors and visible field ordinals

struct MatchRule {
    var texts: [String] = []
    var roles: [String] = []
    var fieldIndex: Int = 0 // 0 = label match, -1 = last visible field
}

func nodeMatches(_ n: AXNode, _ r: MatchRule) -> Bool {
    if !r.roles.isEmpty && !r.roles.contains(n.role) { return false }
    return r.texts.isEmpty || r.texts.contains { containsText(n.searchText, $0) }
}

func visibleFields(_ nodes: [AXNode]) -> [AXNode] {
    nodes.filter { $0.role == "AXTextField" || $0.role == "AXTextArea" }
        .filter { ($0.frame?.width ?? 0) > 24 && ($0.frame?.height ?? 0) > 12 }
        .sorted { a, b in
            let ay = a.frame!.origin.y, by = b.frame!.origin.y
            if abs(ay - by) > 4 { return ay < by }
            return a.frame!.origin.x < b.frame!.origin.x
        }
}

func fieldNode(_ nodes: [AXNode], _ index: Int, _ o: Options) -> AXNode {
    let fields = visibleFields(nodes)
    let actual = index == -1 ? fields.count : index
    guard actual >= 1, actual <= fields.count else {
        fail(kTimeout, "expected visible text field #\(actual), found \(fields.count)", o,
             ["code": "MAC_QA_FIELD_NOT_FOUND"])
    }
    return fields[actual - 1]
}

func candidateNodes(_ nodes: [AXNode], _ r: MatchRule, _ o: Options) -> [AXNode] {
    if r.fieldIndex != 0 { return [fieldNode(nodes, r.fieldIndex, o)] }
    var hits = nodes.filter { nodeMatches($0, r) && $0.enabled }
    if hits.isEmpty { hits = nodes.filter { nodeMatches($0, r) } }
    if r.roles.isEmpty {
        let pressable = hits.filter { $0.actions.contains(kAXPressAction as String) }
        if !pressable.isEmpty { hits = pressable }
    }
    return hits
}

// MARK: - Scroll only the conversation scroller to reveal pushed-off cards

var lastTimelineScroll = Date(timeIntervalSince1970: 0)
var scrollTick = 0

func scrollTimelineIfNeeded(_ app: AXUIElement, _ o: Options) {
    guard Date().timeIntervalSince(lastTimelineScroll) > 0.7 else { return }
    let nodes = collect(app, maxDepth: 12)
    let composerBottom = visibleFields(nodes).last?.frame?.maxY ?? CGFloat.greatestFiniteMagnitude
    guard let area = nodes.first(where: { n in
        guard n.role == "AXScrollArea", let f = n.frame, f.height > 180, f.width > 220 else { return false }
        guard f.maxY <= composerBottom + 24 else { return false }
        return nodes.contains { child in
            guard let cf = child.frame else { return false }
            return f.contains(cf.origin) && !child.searchText.isEmpty
        }
    }), let f = area.frame else { return }
    scrollTick += 1
    let down = scrollTick % 2 == 1
    if let bars = axValue(area.element, kAXVerticalScrollBarAttribute as String) as? [AXUIElement],
       let bar = bars.first, let v = axValue(bar, kAXValueAttribute as String) as? NSNumber,
       AXUIElementSetAttributeValue(bar, kAXValueAttribute as CFString,
           NSNumber(value: min(1.0, max(0.0, v.doubleValue + (down ? 0.35 : -0.35)))) as CFTypeRef) == .success {
        lastTimelineScroll = Date()
        return
    }
    let p = CGPoint(x: f.origin.x + f.width / 2, y: f.origin.y + f.height / 2)
    CGEvent(mouseEventSource: nil, mouseType: .mouseMoved, mouseCursorPosition: p, mouseButton: .left)?
        .post(tap: .cghidEventTap)
    CGEvent(scrollWheelEvent2Source: nil, units: .line, wheelCount: 1,
            wheel1: down ? 3 : -3, wheel2: 0, wheel3: 0)?.post(tap: .cghidEventTap)
    lastTimelineScroll = Date()
}

// MARK: - Commands

func ownExecutablePath() -> String {
    if let env = ProcessInfo.processInfo.environment["MAC_QA_DRIVER_BIN"] { return env }
    return URL(fileURLWithPath: CommandLine.arguments[0])
        .resolvingSymlinksInPath().path
}

func runProc(_ path: String, _ args: [String]) -> (Int32, String) {
    let p = Process(); p.executableURL = URL(fileURLWithPath: path); p.arguments = args
    let out = Pipe(); p.standardOutput = out; p.standardError = out
    do { try p.run(); p.waitUntilExit() } catch { return (-1, "\(error)") }
    let text = String(data: out.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
    return (p.terminationStatus, text.trimmingCharacters(in: .whitespacesAndNewlines))
}

func grantAccessibility(_ client: String, _ o: Options) -> [String: Any] {
    let db = "/Library/Application Support/com.apple.TCC/TCC.db"
    let escaped = client.replacingOccurrences(of: "'", with: "''")
    let now = Int(Date().timeIntervalSince1970)
    let sql = "INSERT OR REPLACE INTO access(service,client,client_type,auth_value,auth_reason,auth_version,csreq,policy_id,indirect_object_identifier_type,indirect_object_identifier,indirect_object_code_identity,flags,last_modified) VALUES('kTCCServiceAccessibility','\(escaped)',1,2,4,1,NULL,NULL,0,'UNUSED',NULL,0,\(now));"
    let verify = "SELECT auth_value FROM access WHERE service='kTCCServiceAccessibility' AND client='\(escaped)' AND client_type=1 AND indirect_object_identifier='UNUSED';"
    var attempts: [[String: Any]] = []
    var written = false
    for i in 1...5 {
        let r = runProc("/usr/bin/sudo", ["/usr/bin/sqlite3", "-cmd", ".timeout 10000", db, sql])
        attempts.append(["attempt": i, "exit": r.0, "output": r.1])
        if r.0 == 0 { written = true; break }
        Thread.sleep(forTimeInterval: Double(i) * 2)
    }
    guard written else {
        fail(kPermission, "could not write kTCCServiceAccessibility grant to \(db)", o,
             ["code": "MAC_QA_TCC_WRITE_FAILED", "attempts": attempts])
    }
    let read = runProc("/usr/bin/sudo", ["/usr/bin/sqlite3", "-cmd", ".timeout 10000", db, verify])
    guard read.0 == 0 && read.1 == "2" else {
        fail(kPermission, "TCC grant did not read back as allowed (auth_value='\(read.1)')", o,
             ["code": "MAC_QA_TCC_VERIFY_FAILED", "readBack": read.1])
    }
    let restart = runProc("/usr/bin/sudo", ["/usr/bin/launchctl", "stop", "com.apple.tccd"])
    Thread.sleep(forTimeInterval: 2)
    return ["written": true, "authValue": 2,
            "tccdRestart": ["exit": restart.0, "output": restart.1],
            "tccdRestarted": restart.0 == 0, "attempts": attempts]
}

// This process evaluated AXIsProcessTrusted() before provisioning and may
// cache the denial. Re-exec once without --grant-tcc so a fresh process does
// the trust check; if still untrusted it fails truthfully below.
func recheckInFreshProcess(_ o: Options) -> Never {
    let args = CommandLine.arguments.dropFirst().filter { $0 != "--grant-tcc" }
    let p = Process()
    p.executableURL = URL(fileURLWithPath: ownExecutablePath())
    p.arguments = Array(args)
    let out = Pipe(); p.standardOutput = out; p.standardError = out
    do { try p.run(); p.waitUntilExit() } catch {
        fail(kPermission, "could not re-exec driver for a fresh TCC check: \(error)", o,
             ["code": "MAC_QA_RECHECK_FAILED"])
    }
    let text = String(data: out.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
    FileHandle.standardOutput.write(Data(text.utf8))
    exit(p.terminationStatus)
}

func cmdPreflight(_ o: Options) {
    var osName = "unknown", arch = "unknown"
    for (bin, arg, into) in [("/usr/bin/uname", "-s", 0), ("/usr/bin/uname", "-m", 1)] {
        let p = Process(); p.executableURL = URL(fileURLWithPath: bin); p.arguments = [arg]
        let pipe = Pipe(); p.standardOutput = pipe
        do { try p.run(); p.waitUntilExit() } catch { continue }
        let s = String(data: pipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8)?
            .trimmingCharacters(in: .whitespacesAndNewlines) ?? "unknown"
        if into == 0 { osName = s } else { arch = s }
    }
    guard osName == "Darwin" else { fail(kUsage, "macOS driver requires Darwin, got \(osName)", o, ["os": osName]) }

    let client = ownExecutablePath()
    let cgPost: Bool
    if #available(macOS 11.0, *) { cgPost = CGPreflightPostEventAccess() } else { cgPost = false }
    var trusted = AXIsProcessTrusted()
    var grant: [String: Any] = ["attempted": o.grantTCC]
    if !trusted && o.grantTCC {
        let env = ProcessInfo.processInfo.environment
        let hosted = env["GITHUB_ACTIONS"] == "true" && env["RUNNER_TEMP"] != nil
            && env["RUNNER_ENVIRONMENT"] == "github-hosted"
        guard hosted else {
            fail(kPermission, "--grant-tcc is only supported inside an ephemeral GitHub-hosted runner; on a personal Mac add \(client) under System Settings > Privacy & Security > Accessibility",
                 o, ["code": "MAC_QA_GRANT_NOT_ALLOWED", "client": client])
        }
        grant = grantAccessibility(client, o)
        trusted = AXIsProcessTrusted()
        if !trusted { recheckInFreshProcess(o) }
    }
    guard trusted else {
        fail(kPermission, "Accessibility (kTCCServiceAccessibility) is NOT granted to \(client). Hosted runner: re-run 'preflight --grant-tcc'. Developer Mac: add \(client) under System Settings > Privacy & Security > Accessibility. No GUI action was attempted.",
             o, ["code": "MAC_QA_AX_DENIED", "client": client, "grant": grant])
    }
    var appExe = "", appRunning = false, frontmost = false
    let pidValue: Any = {
        guard let p = o.pid ?? (o.app.flatMap { matchedPID(for: $0) }) else { return NSNull() }
        return NSNumber(value: p)
    }()
    if let app = o.app {
        appExe = executablePath(for: app)
        guard FileManager.default.isExecutableFile(atPath: appExe) else {
            fail(kUsage, "app executable missing: \(appExe)", o)
        }
        appRunning = o.pid != nil || matchedPID(for: app) != nil
        if let p = o.pid { frontmost = NSWorkspace.shared.frontmostApplication?.processIdentifier == p }
    }
    emit(["ok": true, "os": osName, "arch": arch, "axTrusted": true,
          "cgPostEventAllowed": cgPost, "tccClient": client, "grant": grant,
          "appExecutable": appExe, "appRunning": appRunning, "pid": pidValue,
          "frontmost": frontmost], o)
}

func cmdWait(_ o: Options) {
    guard o.selector != nil || o.field != nil else { fail(kUsage, "wait requires --selector or --field", o) }
    let (app, pid) = appElement(o)
    ensureFrontmost(app, pid, o)
    let r = o.field.map { MatchRule(fieldIndex: $0) } ?? MatchRule(texts: [o.selector ?? ""])
    let deadline = Date().addingTimeInterval(o.timeout)
    var found: AXNode?
    while Date() < deadline {
        if let h = candidateNodes(collect(app, maxDepth: 12), r, o).first { found = h; break }
        if o.scroll { scrollTimelineIfNeeded(app, o) }
        Thread.sleep(forTimeInterval: 0.2)
    }
    guard let n = found else {
        fail(kTimeout, "selector not present within \(o.timeout)s: \(o.selector ?? "field \(o.field!)")",
             o, ["code": "MAC_QA_SELECTOR_NOT_FOUND"])
    }
    emit(["ok": true, "match": n.dictionary], o)
}

func pressNode(_ n: AXNode, _ o: Options) {
    if n.actions.contains(kAXPressAction as String),
       AXUIElementPerformAction(n.element, kAXPressAction as CFString) == .success { return }
    guard let f = n.frame else { fail(kVerify, "element has no AXPress and no frame", o) }
    clickPoint(CGPoint(x: f.origin.x + f.width / 2, y: f.origin.y + f.height / 2))
}

func cmdClick(_ o: Options) {
    guard o.selector != nil || o.field != nil else { fail(kUsage, "click requires --selector or --field", o) }
    let (app, pid) = appElement(o)
    ensureFrontmost(app, pid, o)
    let r = o.field.map { MatchRule(fieldIndex: $0) } ?? MatchRule(texts: [o.selector ?? ""])
    let deadline = Date().addingTimeInterval(o.timeout)
    var hit: AXNode?
    while Date() < deadline {
        if let h = candidateNodes(collect(app, maxDepth: 12), r, o).first { hit = h; break }
        scrollTimelineIfNeeded(app, o)
        Thread.sleep(forTimeInterval: 0.2)
    }
    guard let n = hit else {
        fail(kTimeout, "nothing to click within \(o.timeout)s: \(o.selector ?? "field \(o.field!)")",
             o, ["code": "MAC_QA_SELECTOR_NOT_FOUND"])
    }
    pressNode(n, o)
    Thread.sleep(forTimeInterval: 0.3)
    emit(["ok": true, "clicked": n.dictionary], o)
}

func fillNode(_ n: AXNode, _ text: String, _ app: AXUIElement, _ o: Options) {
    guard let f = n.frame else { fail(kVerify, "text field has no frame", o) }
    clickPoint(CGPoint(x: f.origin.x + min(f.width / 2, 40), y: f.origin.y + f.height / 2))
    Thread.sleep(forTimeInterval: 0.15)
    chord([kVKCommand, kVKANSIA], .maskCommand)
    Thread.sleep(forTimeInterval: 0.1)
    typeText(text)
    Thread.sleep(forTimeInterval: 0.2)
    let deadline = Date().addingTimeInterval(min(o.timeout, 5))
    while Date() < deadline {
        let fresh = collect(app, maxDepth: 12)
        if let same = fresh.first(where: { sameUI($0, n) }), let v = same.value,
           v.trimmingCharacters(in: .whitespacesAndNewlines) == text.trimmingCharacters(in: .whitespacesAndNewlines) {
            return
        }
        Thread.sleep(forTimeInterval: 0.15)
    }
    fail(kVerify, "typed text did not appear in the field; CGEvent input may be discarded on this runner",
         o, ["code": "MAC_QA_INPUT_SIM"])
}

func cmdFill(_ o: Options) {
    guard let value = o.value, o.field != nil || o.selector != nil else {
        fail(kUsage, "fill requires --field N --value TEXT", o)
    }
    let (app, pid) = appElement(o)
    ensureFrontmost(app, pid, o)
    let r = o.field.map { MatchRule(fieldIndex: $0) } ?? MatchRule(texts: [o.selector ?? ""])
    let deadline = Date().addingTimeInterval(o.timeout)
    var hit: AXNode?
    while Date() < deadline {
        if let h = candidateNodes(collect(app, maxDepth: 12), r, o).first { hit = h; break }
        Thread.sleep(forTimeInterval: 0.2)
    }
    guard let n = hit else { fail(kTimeout, "field not found within \(o.timeout)s", o, ["code": "MAC_QA_FIELD_NOT_FOUND"]) }
    fillNode(n, value, app, o)
    emit(["ok": true, "filled": n.dictionary, "value": value], o)
}

func cmdSend(_ o: Options) {
    guard let text = o.text else { fail(kUsage, "send requires --text TEXT", o) }
    if let marker = o.marker, containsText(text, marker) {
        fail(kUsage, "marker '\(marker)' is literally in --text; a plain answer cannot prove real model output",
             o, ["code": "MAC_QA_MARKER_ECHO"])
    }
    let (app, pid) = appElement(o)
    ensureFrontmost(app, pid, o)
    let composer = fieldNode(collect(app, maxDepth: 12), -1, o)
    fillNode(composer, text, app, o)

    // Use a usable send button immediately; otherwise press Enter exactly once.
    let sendRule = MatchRule(texts: ["发送"], roles: ["AXButton"])
    if let btn = candidateNodes(collect(app, maxDepth: 12), sendRule, o).first {
        pressNode(btn, o)
    } else {
        chord([kVKReturn], CGEventFlags(rawValue: 0))
    }

    var echo: AXNode?
    var answer: AXNode?
    let tail = Date().addingTimeInterval(o.timeout)
    while Date() < tail {
        let nodes = collect(app, maxDepth: 12)
        let cleared = (nodes.first { sameUI($0, composer) }?.value ?? "")
            .trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        if echo == nil && cleared {
            // Message bubbles are SelectableText -> AXTextField/AXTextArea on
            // Flutter macOS; exclude only the composer by identity/frame.
            echo = nodes.first { n in
                guard !sameUI(n, composer), let v = n.value else { return false }
                return containsText(v, text)
            }
        }
        if let marker = o.marker {
            answer = nodes.first { n in
                guard !sameUI(n, composer), let v = n.value, containsText(v, marker) else { return false }
                return !containsText(v, text) // never accept the prompt echo
            }
        }
        if echo != nil && (o.marker == nil || answer != nil) { break }
        scrollTimelineIfNeeded(app, o)
        Thread.sleep(forTimeInterval: 0.25)
    }
    guard echo != nil else {
        fail(kTimeout, "sent text did not appear as a chat message within \(o.timeout)s", o,
             ["code": "MAC_QA_NO_ECHO"])
    }
    if let marker = o.marker {
        guard let answer else {
            fail(kTimeout, "no answer containing '\(marker)' within \(o.timeout)s (prompt echo excluded)",
                 o, ["code": "MAC_QA_MARKER_TIMEOUT"])
        }
        emit(["ok": true, "sent": text, "marker": marker, "answer": answer.dictionary], o)
    } else {
        emit(["ok": true, "sent": text, "echo": echo!.dictionary], o)
    }
}

// Record the target's own windows before clicking, then accept only NEW
// non-main windows/sheets of that same app as the native panel. No title or
// locale check is required, and other running apps are never touched.
func ownWindowElements(_ app: AXUIElement) -> [AXUIElement] {
    collect(app, maxDepth: 10).compactMap { n in
        (n.role == "AXWindow" || n.role == "AXSheet") ? n.element : nil
    }
}

func panelRoots(_ app: AXUIElement, excluding known: [AXUIElement]) -> [AXUIElement] {
    let main = axValue(app, kAXMainWindowAttribute as String) as? AXUIElement
    return ownWindowElements(app).filter { el in
        if let m = main, CFEqual(el, m) { return false }
        return !known.contains { CFEqual($0, el) }
    }
}

func cmdChooseDirectory(_ o: Options) {
    guard let path = o.path, path.hasPrefix("/") else { fail(kUsage, "choose-directory requires absolute --path", o) }
    let (app, pid) = appElement(o)
    ensureFrontmost(app, pid, o)
    let beforeWindows = ownWindowElements(app)
    let button = MatchRule(texts: [o.button ?? "选择项目目录"])
    let clickDeadline = Date().addingTimeInterval(o.timeout)
    var clicked = false
    while Date() < clickDeadline {
        if let b = candidateNodes(collect(app, maxDepth: 12), button, o).first {
            pressNode(b, o); clicked = true; break
        }
        Thread.sleep(forTimeInterval: 0.2)
    }
    guard clicked else { fail(kTimeout, "directory button not found within \(o.timeout)s", o, ["code": "MAC_QA_SELECTOR_NOT_FOUND"]) }

    let panelDeadline = Date().addingTimeInterval(o.timeout)
    var panel: AXUIElement?
    while Date() < panelDeadline {
        if let p = panelRoots(app, excluding: beforeWindows).first { panel = p; break }
        Thread.sleep(forTimeInterval: 0.25)
    }
    guard let panelEl = panel else {
        fail(kTimeout, "native directory panel did not open under the target app; nothing was confirmed",
             o, ["code": "MAC_QA_PANEL_NOT_FOUND"])
    }
    chord([kVKCommand, kVKShift, kVKANSIG], [.maskCommand, .maskShift])
    Thread.sleep(forTimeInterval: 0.4)
    guard let field = collect(panelEl, maxDepth: 10).first(where: {
        $0.role == "AXTextField" && ($0.frame?.width ?? 0) > 40
    }) else {
        fail(kVerify, "directory panel has no Go-to-folder text field", o, ["code": "MAC_QA_PANEL_FIELD_NOT_FOUND"])
    }
    fillNode(field, path, panelEl, o)
    chord([kVKReturn], CGEventFlags(rawValue: 0))
    Thread.sleep(forTimeInterval: 0.5)
    var open = !panelRoots(app, excluding: beforeWindows).isEmpty
    if open {
        let openRule = MatchRule(texts: ["打开", "Open", "选择", "Choose"], roles: ["AXButton"])
        if let b = panelRoots(app, excluding: beforeWindows).flatMap({ collect($0, maxDepth: 8) }).first(where: { nodeMatches($0, openRule) }) {
            pressNode(b, o)
            Thread.sleep(forTimeInterval: 0.5)
            open = !panelRoots(app, excluding: beforeWindows).isEmpty
        }
    }
    guard !open else { fail(kVerify, "native directory panel is still open", o, ["code": "MAC_QA_PANEL_STUCK"]) }
    let verifyDeadline = Date().addingTimeInterval(o.timeout)
    var verified = false
    while Date() < verifyDeadline {
        if collect(app, maxDepth: 12).contains(where: { containsText($0.searchText, "项目目录：\(path)") }) {
            verified = true; break
        }
        Thread.sleep(forTimeInterval: 0.25)
    }
    guard verified else {
        fail(kVerify, "proposal card does not show 项目目录：\(path)", o, ["code": "MAC_QA_DIRECTORY_NOT_APPLIED"])
    }
    emit(["ok": true, "path": path, "proposalCardVerified": true], o)
}

// MARK: - Dispatch

let o = Options.parse(CommandLine.arguments)

switch o.command {
case "preflight": cmdPreflight(o)
case "wait": cmdWait(o)
case "click": cmdClick(o)
case "fill": cmdFill(o)
case "send": cmdSend(o)
case "choose-directory": cmdChooseDirectory(o)
case "help", "": usage(o)
default: fail(kUsage, "unknown command '\(o.command)'", o)
}
