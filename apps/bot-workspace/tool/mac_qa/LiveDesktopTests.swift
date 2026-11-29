// Real native macOS desktop journey for the packaged bot-workspace app.
//
// Scope: this file is the XCTest-case half of the hosted QA job. The runner
// copies the real DMG app into $BW_QA_WORK/bot_workspace.app, provisions the
// dedicated Ollama model, and launches this test with BW_QA_WORK (plus an
// optional BW_QA_SNAPSHOT) in the test process environment. All interaction
// uses Apple XCUITest queries, clicks and keyboard actions; nothing injects
// application state, store/configuration, accessibility permissions or UI.
// An unreachable native directory picker is reported as a failure with an
// explicit manual requirement, never worked around.
//
// The baseline/expected manifests and the final after-apply manifest belong to
// run.sh. This test only reads them and writes intermediate C2 manifests.

import Foundation
import XCTest

@MainActor
final class LiveDesktopTests: XCTestCase {

    // MARK: - Fixed scenario (identical to run.sh's hosted desktop journey)

    private enum Scenario {
        static let bundleIdentifier = "dev.botworkspace.botWorkspace"
        static let provider = "ollama-qa"
        static let model = "bot-workspace-qwen3-4b"
        static let owner = "QA Director"
        static let projectName = "QA Empty Project"
        static let title = "QA Empty Project Handoff"
        static let readyMarker = "BW_NATIVE_READY"
        static let handoffMarker = "BW_HANDOFF_OK"
        static let reportBytes = "e2e-sample\n"
        static let scope = "In the independent working copy only, use write to create report.txt with exact UTF-8 content e2e-sample followed by one LF. Read report.txt to verify the write. Call workspace_list_context to obtain verificationToolCallIds, then call workspace_stage_delivery with the real verification IDs and a short summary. Do not use the original project path or create any other file."
        static let baselineManifest = "# bw-e2e-snapshot-v1\n.\tD\t\(String(repeating: "0", count: 64))\n"
    }

    private struct Work {
        let root: URL
        let app: URL
        let project: URL
        let data: URL
        let home: URL
        let evidence: URL
        let snapshot: URL
        let baseline: URL
        let expected: URL
    }

    private struct JourneyFailure: Error {
        let stage: String
        let detail: String
        let manualRequirement: String?

        var message: String {
            guard let manualRequirement = manualRequirement, !manualRequirement.isEmpty else {
                return detail
            }
            return "\(detail) MANUAL REQUIREMENT: \(manualRequirement)"
        }
    }

    private var work: Work?
    private var app: XCUIApplication?
    private var stageName = "bootstrap"

    // MARK: - Test entry point

    func testLiveDesktopEmptyProjectJourney() throws {
        defer { app?.terminate() }
        do {
            try bootstrap()
            try verifyC1()
            try journey()
            writeResult(status: "passed", failure: nil)
        } catch let failure as JourneyFailure {
            writeResult(status: "failed", failure: failure)
            XCTFail("Stage \"\(failure.stage)\" failed: \(failure.message)")
        } catch {
            let failure = JourneyFailure(
                stage: stageName,
                detail: "unexpected error: \(error)",
                manualRequirement: nil
            )
            writeResult(status: "failed", failure: failure)
            XCTFail("Stage \"\(failure.stage)\" failed: \(failure.message)")
        }
    }

    // MARK: - Contract and stage logging

    private func bootstrap() throws {
        let env = ProcessInfo.processInfo.environment
        guard let rawWork = env["BW_QA_WORK"] ?? env["TEST_RUNNER_BW_QA_WORK"],
              !rawWork.isEmpty, rawWork.hasPrefix("/") else {
            throw JourneyFailure(
                stage: "bootstrap",
                detail: "BW_QA_WORK is missing or not an absolute path (expected the hosted QA work root).",
                manualRequirement: nil
            )
        }
        let root = URL(fileURLWithPath: rawWork).standardizedFileURL
        let work = Work(
            root: root,
            app: root.appendingPathComponent("bot_workspace.app"),
            project: root.appendingPathComponent("project"),
            data: root.appendingPathComponent("data"),
            home: root.appendingPathComponent("home"),
            evidence: root.appendingPathComponent("evidence"),
            snapshot: URL(
                fileURLWithPath: env["BW_QA_SNAPSHOT"]
                    ?? URL(fileURLWithPath: #filePath)
                        .deletingLastPathComponent()
                        .appendingPathComponent("../../test/e2e/snapshot.sh")
                        .standardizedFileURL.path
            ).standardizedFileURL,
            baseline: root.appendingPathComponent("evidence/baseline.txt"),
            expected: root.appendingPathComponent("evidence/expected.txt")
        )
        self.work = work

        try createDirectoryIfMissing(work.evidence)
        for directory in [work.project, work.data, work.home] {
            guard isDirectory(directory) else {
                throw JourneyFailure(
                    stage: "bootstrap",
                    detail: "required work directory is missing: \(directory.path)",
                    manualRequirement: nil
                )
            }
        }
        guard isDirectory(work.app),
              FileManager.default.isExecutableFile(
                  atPath: work.app.appendingPathComponent("Contents/MacOS/bot_workspace").path
              ) else {
            throw JourneyFailure(
                stage: "bootstrap",
                detail: "packaged app is missing or not executable: \(work.app.path)",
                manualRequirement: nil
            )
        }
        guard Bundle(url: work.app)?.bundleIdentifier == Scenario.bundleIdentifier else {
            throw JourneyFailure(
                stage: "bootstrap",
                detail: "packaged app bundle identifier is \(Bundle(url: work.app)?.bundleIdentifier ?? "none"), expected \(Scenario.bundleIdentifier).",
                manualRequirement: nil
            )
        }
        guard FileManager.default.isReadableFile(atPath: work.snapshot.path) else {
            throw JourneyFailure(
                stage: "bootstrap",
                detail: "snapshot helper is missing or not executable: \(work.snapshot.path) (set BW_QA_SNAPSHOT)",
                manualRequirement: nil
            )
        }

        writeJSON([
            "status": "started",
            "test": "testLiveDesktopEmptyProjectJourney",
            "bundleIdentifier": Scenario.bundleIdentifier,
            "work": work.root.path,
        ], to: work.evidence.appendingPathComponent("xctest-handshake.json"))
        mark("Handshake: XCUITest started against the real packaged app")
    }

    private func mark(_ name: String) {
        stageName = name
        let line = "\(ISO8601DateFormatter().string(from: Date())) \(name)\n"
        print("[QA] \(line)", terminator: "")
        guard let evidence = work?.evidence else { return }
        let url = evidence.appendingPathComponent("xctest-milestones.txt")
        if FileManager.default.fileExists(atPath: url.path),
           let handle = try? FileHandle(forWritingTo: url) {
            handle.seekToEndOfFile()
            handle.write(Data(line.utf8))
            try? handle.close()
        } else {
            try? line.write(to: url, atomically: true, encoding: .utf8)
        }
    }

    // MARK: - C1/C2/C3 source checks

    private func verifyC1() throws {
        guard let work = work else { return }
        mark("C1: Verify the fixed empty non-Git source and preserve run.sh manifests")
        try assertEmptySource("C1 baseline")
        let baseline = try String(contentsOf: work.baseline, encoding: .utf8)
        guard baseline == Scenario.baselineManifest else {
            throw JourneyFailure(
                stage: stageName,
                detail: "baseline.txt does not match the expected empty-directory manifest; refusing to rewrite it.",
                manualRequirement: nil
            )
        }
        guard FileManager.default.fileExists(atPath: work.expected.path) else {
            throw JourneyFailure(
                stage: stageName,
                detail: "expected.txt is missing; the fixed C3 expectation must exist before the model runs.",
                manualRequirement: nil
            )
        }
    }

    private func snapshotAndCompare(_ name: String) throws {
        guard let work = work else { return }
        // The independent byte-level assertion must precede any evidence write.
        try assertEmptySource("C2 \(name)")
        let manifest = work.evidence.appendingPathComponent(name)
        try runHelper(["snapshot", work.project.path, manifest.path, "--dirs", "--all"])
        try runHelper(["compare", work.baseline.path, manifest.path])
        mark("C2: \(name) matches the empty-source baseline")
    }

    private func assertEmptySource(_ label: String) throws {
        guard let work = work else { return }
        let entries: [URL]
        do {
            entries = try FileManager.default.contentsOfDirectory(
                at: work.project,
                includingPropertiesForKeys: nil,
                options: []
            )
        } catch {
            throw JourneyFailure(stage: label, detail: "cannot list source directory: \(error)", manualRequirement: nil)
        }
        if !entries.isEmpty {
            throw JourneyFailure(
                stage: label,
                detail: "source directory was modified before apply: \(entries.map(\.lastPathComponent).sorted().joined(separator: ", "))",
                manualRequirement: nil
            )
        }
        var ancestor = work.project
        while true {
            if FileManager.default.fileExists(atPath: ancestor.appendingPathComponent(".git").path) {
                throw JourneyFailure(
                    stage: label,
                    detail: "a .git entry exists above the source fixture at \(ancestor.path)/.git",
                    manualRequirement: nil
                )
            }
            if ancestor.path == "/" { break }
            ancestor = ancestor.deletingLastPathComponent()
        }
    }

    private func assertAppliedBytes() throws {
        guard let work = work else { return }
        let entries: [URL]
        do {
            entries = try FileManager.default.contentsOfDirectory(
                at: work.project,
                includingPropertiesForKeys: [.isSymbolicLinkKey],
                options: []
            )
        } catch {
            throw JourneyFailure(stage: stageName, detail: "cannot list applied source directory: \(error)", manualRequirement: nil)
        }
        guard entries.count == 1, entries[0].lastPathComponent == "report.txt" else {
            throw JourneyFailure(
                stage: stageName,
                detail: "apply produced unexpected paths: \(entries.map(\.lastPathComponent).sorted().joined(separator: ", "))",
                manualRequirement: nil
            )
        }
        guard !isSymbolicLink(entries[0]) else {
            throw JourneyFailure(
                stage: stageName,
                detail: "apply produced a symbolic link instead of a regular report.txt",
                manualRequirement: nil
            )
        }
        let bytes = try Data(contentsOf: entries[0])
        guard bytes == Data(Scenario.reportBytes.utf8) else {
            throw JourneyFailure(
                stage: stageName,
                detail: "applied report.txt bytes differ from the fixed e2e-sample\\n expectation",
                manualRequirement: nil
            )
        }
        // run.sh owns the final manifest and the exact compare against expected.txt.
        let baseline = try String(contentsOf: work.baseline, encoding: .utf8)
        guard baseline == Scenario.baselineManifest else {
            throw JourneyFailure(stage: stageName, detail: "run.sh baseline.txt changed during the journey", manualRequirement: nil)
        }
    }

    private func runHelper(_ arguments: [String]) throws {
        guard let work = work else { return }
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/bash")
        process.arguments = [work.snapshot.path] + arguments
        let output = Pipe()
        process.standardOutput = output
        process.standardError = output
        do {
            try process.run()
        } catch {
            throw JourneyFailure(stage: stageName, detail: "snapshot helper could not start: \(error)", manualRequirement: nil)
        }
        let text = String(decoding: output.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
        process.waitUntilExit()
        guard process.terminationStatus == 0 else {
            throw JourneyFailure(
                stage: stageName,
                detail: "snapshot helper failed (\(arguments.joined(separator: " "))): \(text.trimmingCharacters(in: .whitespacesAndNewlines))",
                manualRequirement: nil
            )
        }
    }

    // MARK: - Native desktop journey

    private func journey() throws {
        guard let work = work else { return }
        let app = XCUIApplication(url: work.app)
        app.launchEnvironment["HOME"] = work.home.path
        app.launchEnvironment["BOT_WORKSPACE_DATA_DIR"] = work.data.path
        app.launch()
        self.app = app
        guard app.wait(for: .runningForeground, timeout: 30),
              app.windows.firstMatch.waitForExistence(timeout: 30),
              app.windows.firstMatch.isHittable else {
            throw JourneyFailure(
                stage: "launch",
                detail: "XCUIApplication(url:) did not bring \(work.app.path) to the foreground with a visible window.",
                manualRequirement: "A human must launch the installed bot_workspace.app and perform the journey manually."
            )
        }

        mark("S1: Configure the real model through the visible desktop")
        try waitForText("模型配置", timeout: 60, app: app)
        try click("使用本机 OMP 配置", app: app)
        let fields = app.textFields
        guard fields.count >= 2 else {
            throw JourneyFailure(
                stage: stageName,
                detail: "model configuration exposes \(fields.count) text fields; expected provider and model fields.",
                manualRequirement: "A human must fill the provider \(Scenario.provider) and model \(Scenario.model) in the real app."
            )
        }
        try fill(fields.element(boundBy: 0), with: Scenario.provider)
        try fill(fields.element(boundBy: 1), with: Scenario.model)
        try click("我已了解并同意上述数据边界", app: app)
        try click("保存配置", app: app)
        try waitForText("主管", timeout: 120, app: app)
        try send(
            "Return only the result of joining the words BW, NATIVE, and READY with underscores. Do not call any tools.",
            marker: Scenario.readyMarker,
            app: app
        )

        mark("S1: Confirm a model-proposed project role using the system directory picker")
        try send(
            "Call workspace_propose_bot exactly once with name '\(Scenario.owner)', projectName '\(Scenario.projectName)', and persona 'Synthetic project owner; work only within the approved scope and never delegate this QA exercise.' Do not just describe a proposal.",
            marker: nil,
            app: app
        )
        try waitForText("设岗确认：\(Scenario.owner)", timeout: 150, app: app, scroll: true)
        try chooseProjectDirectory(work.project.path, app: app)
        try click("确认设岗", app: app)
        // workspace_controller.dart:355 emits "已确认设岗：<name>。"; run.sh waits
        // for the shorter public label, which matches both confirmation notices.
        try waitForText("已确认", timeout: 90, app: app, scroll: true)
        try snapshotAndCompare("after-setup.txt")

        mark("S2: Deliver a real read-only handoff and observe its return in the supervisor chat")
        try send(
            "Call workspace_list_context for '\(Scenario.owner)' and then workspace_handoff with their actual recipientBotId and title '\(Scenario.title)'. Transfer only these instructions: Call workspace_report_handoff with text BW_HANDOFF_OK. Do not request implementation or change any files.",
            marker: nil,
            app: app
        )
        try waitForText("主管 → \(Scenario.owner)", timeout: 150, app: app, scroll: true)
        try waitForText("\(Scenario.owner) 回传：\(Scenario.handoffMarker)", timeout: 150, app: app, scroll: true)

        mark("S4: Quote the handoff and request explicit implementation approval")
        try click("引用事项", app: app)
        try waitForText("引用：事项：\(Scenario.title)", timeout: 60, app: app)
        try send(
            "Use workspace_request_implementation for the quoted item. This message is not approval. Ask for confirmation using the following scope: \(Scenario.scope)",
            marker: nil,
            app: app
        )
        try waitForText("确认实施范围", timeout: 150, app: app, scroll: true)
        try snapshotAndCompare("before-approval.txt")
        try click("确认实施", app: app)

        mark("S5: Review the staged delivery and verify the original directory is unchanged")
        try waitForText("等待确认应用", timeout: 240, app: app, scroll: true)
        try snapshotAndCompare("before-apply.txt")
        try click("查看变更", app: app)
        try waitForText("检查交付变更", timeout: 60, app: app)
        try waitForText("report.txt · 新增", timeout: 60, app: app)
        try waitForText("── 交付内容 (11 字节) ──", timeout: 60, app: app)
        try waitForText("e2e-sample", timeout: 60, app: app)
        try click("关闭", app: app)
        try snapshotAndCompare("after-review.txt")

        mark("S6: Apply through the chat card and verify exact final paths and bytes")
        try click("确认应用到项目", app: app)
        try waitForText("已应用", timeout: 240, app: app, scroll: true)
        try assertAppliedBytes()
        mark("PASS: Visible desktop and real model delivered the fixed report to the empty non-Git project")
    }

    // MARK: - XCUITest interaction helpers

    private func waitForText(
        _ needle: String,
        timeout: TimeInterval,
        app: XCUIApplication,
        scroll: Bool = false
    ) throws {
        let predicate = NSPredicate(format: "label CONTAINS[c] %@ OR value CONTAINS[c] %@", needle, needle)
        let query = app.descendants(matching: .any).matching(predicate)
        let deadline = Date().addingTimeInterval(timeout)
        var lastScroll = Date.distantPast
        while Date() < deadline {
            if query.firstMatch.exists { return }
            if scroll, Date().timeIntervalSince(lastScroll) >= 2 {
                let scroller = app.scrollViews.firstMatch
                if scroller.exists { scroller.scroll(byDeltaX: 0, deltaY: -320) }
                lastScroll = Date()
            }
            Thread.sleep(forTimeInterval: 0.5)
        }
        throw JourneyFailure(
            stage: stageName,
            detail: "expected visible text \"\(needle)\" did not appear within \(Int(timeout))s.",
            manualRequirement: "A human must inspect and continue this step in the real app; XCUITest could not observe the expected UI."
        )
    }

    private func click(_ label: String, app: XCUIApplication) throws {
        let predicate = NSPredicate(format: "label == %@ OR identifier == %@", label, label)
        for attempt in 0..<4 {
            for type in [XCUIElement.ElementType.button, .radioButton, .checkBox, .staticText, .any] {
                let element = app.descendants(matching: type).matching(predicate).firstMatch
                if element.exists && element.isEnabled && element.isHittable {
                    element.click()
                    return
                }
            }
            if attempt < 3 {
                let scroller = app.scrollViews.firstMatch
                if scroller.exists { scroller.scroll(byDeltaX: 0, deltaY: -320) }
                Thread.sleep(forTimeInterval: 0.4)
            }
        }
        throw JourneyFailure(
            stage: stageName,
            detail: "clickable control \"\(label)\" was not exposed by XCUITest.",
            manualRequirement: "A human must click \"\(label)\" in the real app and continue the journey manually."
        )
    }

    private func fill(_ field: XCUIElement, with text: String) throws {
        guard field.exists, field.isEnabled, field.isHittable else {
            throw JourneyFailure(
                stage: stageName,
                detail: "text field is not available for input.",
                manualRequirement: "A human must type \"\(text)\" into the real configuration form."
            )
        }
        field.click()
        field.typeKey("a", modifierFlags: [.command])
        field.typeText(text)
    }

    private func send(_ text: String, marker: String?, app: XCUIApplication) throws {
        let fields = app.textFields
        guard fields.count > 0 else {
            throw JourneyFailure(
                stage: stageName,
                detail: "composer text field was not exposed by XCUITest.",
                manualRequirement: "A human must send the prepared message in the real app."
            )
        }
        let composer = fields.element(boundBy: fields.count - 1)
        guard composer.exists, composer.isEnabled, composer.isHittable else {
            throw JourneyFailure(
                stage: stageName,
                detail: "composer text field is not interactive.",
                manualRequirement: "A human must send the prepared message in the real app."
            )
        }
        composer.click()
        composer.typeKey("a", modifierFlags: [.command])
        composer.typeText(text)
        let sendButton = app.buttons["发送"]
        if !sendButton.exists || !sendButton.isEnabled || !sendButton.isHittable {
            let sendPredicate = NSPredicate(format: "label == %@ OR identifier == %@", "发送", "发送")
            let alternative = app.descendants(matching: .any).matching(sendPredicate).firstMatch
            if alternative.exists && alternative.isEnabled && alternative.isHittable {
                alternative.click()
                if let marker = marker { try waitForText(marker, timeout: 150, app: app, scroll: true) }
                return
            }
        }
        guard sendButton.exists, sendButton.isEnabled, sendButton.isHittable else {
            throw JourneyFailure(
                stage: stageName,
                detail: "composer send button did not become enabled after typing.",
                manualRequirement: "A human must send the prepared message in the real app."
            )
        }
        sendButton.click()
        if let marker = marker {
            try waitForText(marker, timeout: 150, app: app, scroll: true)
        }
    }

    /// Uses only the native macOS directory picker's own keyboard actions.
    /// No UserDefaults, store, config, synthetic events or accessibility writes.
    private func chooseProjectDirectory(_ path: String, app: XCUIApplication) throws {
        // The app opens the real NSOpenPanel from getDirectoryPath() at
        // lib/ui/workspace_cards.dart:209-215 via "选择项目目录"; the selected
        // absolute path is rendered as "项目目录：<path>" at line 190.
        let manual = "A human must click 选择项目目录 in the real app, choose \(path) in the native macOS directory picker, then continue with 确认设岗."
        let panelServiceIdentifiers = [
            "com.apple.appkit.xpc.openAndSavePanelService",
            "com.apple.openAndSavePanelService",
        ]
        var serviceWasRunning: [String: Bool] = [:]
        for identifier in panelServiceIdentifiers {
            serviceWasRunning[identifier] = XCUIApplication(bundleIdentifier: identifier).exists
        }
        let sheetsBefore = app.sheets.count
        try click("选择项目目录", app: app)

        let deadline = Date().addingTimeInterval(25)
        var panel: XCUIApplication?
        var sheet: XCUIElement?
        while Date() < deadline {
            // The target app's own newly presented sheet is authoritative.
            if app.sheets.count > sheetsBefore {
                let candidate = app.sheets.element(boundBy: app.sheets.count - 1)
                if candidate.exists, candidate.textFields.count > 0 || candidate.buttons.count > 0 {
                    sheet = candidate
                    break
                }
            }
            // Otherwise accept only a known NSOpenPanel host that was not
            // running before this action and now owns a picker window.
            for identifier in panelServiceIdentifiers where serviceWasRunning[identifier] == false {
                let candidate = XCUIApplication(bundleIdentifier: identifier)
                if candidate.exists, candidate.windows.count > 0 {
                    panel = candidate
                    break
                }
            }
            if panel != nil || sheet != nil { break }
            Thread.sleep(forTimeInterval: 0.5)
        }
        guard panel != nil || sheet != nil else {
            throw JourneyFailure(
                stage: stageName,
                detail: "the native system directory picker was not presented by 选择项目目录 or is not queryable through XCUITest.",
                manualRequirement: manual
            )
        }

        func pressReturn() {
            if let panel = panel {
                panel.typeKey(.return, modifierFlags: [])
            } else {
                app.typeKey(.return, modifierFlags: [])
            }
        }
        func panelFields() -> XCUIElementQuery {
            panel?.textFields ?? app.textFields
        }
        func panelIsOpen() -> Bool {
            if let panel = panel { return panel.windows.count > 0 }
            return sheet?.exists ?? false
        }

        if let panel = panel {
            panel.activate()
            panel.typeKey("g", modifierFlags: [.command, .shift])
        } else {
            app.activate()
            app.typeKey("g", modifierFlags: [.command, .shift])
        }

        let goField = panelFields().firstMatch
        guard goField.waitForExistence(timeout: 10) else {
            throw JourneyFailure(
                stage: stageName,
                detail: "Cmd-Shift-G did not expose the picker's Go to Folder field.",
                manualRequirement: manual
            )
        }
        goField.click()
        goField.typeText(path)
        goField.typeKey(.return, modifierFlags: [])
        Thread.sleep(forTimeInterval: 0.5)
        pressReturn()

        let closeDeadline = Date().addingTimeInterval(15)
        while panelIsOpen(), Date() < closeDeadline {
            Thread.sleep(forTimeInterval: 0.5)
        }
        if panelIsOpen() {
            let chooseLabels = ["选取", "打开", "Choose", "Open", "OK"]
            for label in chooseLabels {
                let buttons = (panel?.buttons ?? app.buttons)
                    .matching(NSPredicate(format: "label == %@", label))
                if let button = buttons.allElementsBoundByIndex.first(where: { $0.exists && $0.isEnabled }) {
                    button.click()
                    break
                }
            }
        }
        let dismissDeadline = Date().addingTimeInterval(10)
        while panelIsOpen(), Date() < dismissDeadline {
            Thread.sleep(forTimeInterval: 0.5)
        }
        guard !panelIsOpen() else {
            throw JourneyFailure(
                stage: stageName,
                detail: "the native directory picker did not close after choosing \(path).",
                manualRequirement: manual
            )
        }
        try waitForText("项目目录：\(path)", timeout: 30, app: app)
        mark("System directory picker selected \(path) through real keyboard actions")
    }

    // MARK: - Filesystem and result helpers

    private func isDirectory(_ url: URL) -> Bool {
        var flag: ObjCBool = false
        return FileManager.default.fileExists(atPath: url.path, isDirectory: &flag) && flag.boolValue
    }

    private func isSymbolicLink(_ url: URL) -> Bool {
        guard let values = try? url.resourceValues(forKeys: [.isSymbolicLinkKey]) else { return false }
        return values.isSymbolicLink ?? false
    }

    private func createDirectoryIfMissing(_ url: URL) throws {
        guard !isDirectory(url) else { return }
        do {
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        } catch {
            throw JourneyFailure(stage: "bootstrap", detail: "cannot create \(url.path): \(error)", manualRequirement: nil)
        }
    }

    private func writeJSON(_ payload: [String: Any], to url: URL) {
        guard let data = try? JSONSerialization.data(withJSONObject: payload, options: [.sortedKeys]) else { return }
        try? data.write(to: url, options: .atomic)
    }

    private func writeResult(status: String, failure: JourneyFailure?) {
        guard let work = work else { return }
        var payload: [String: Any] = [
            "status": status,
            "test": "testLiveDesktopEmptyProjectJourney",
            "stage": failure?.stage ?? stageName,
            "bundleIdentifier": Scenario.bundleIdentifier,
            "work": work.root.path,
        ]
        if let failure = failure {
            payload["detail"] = failure.detail
            payload["manualRequirement"] = failure.manualRequirement ?? "none"
        }
        writeJSON(payload, to: work.evidence.appendingPathComponent("xctest-result.json"))
    }
}
