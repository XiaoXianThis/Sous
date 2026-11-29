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
import CoreGraphics

@MainActor
final class LiveDesktopTests: XCTestCase {

    // MARK: - Fixed scenario (identical to run.sh's hosted desktop journey)

    /// Bounded diagnostic payload attached only to a stage failure.
    private struct FailureEvidence {
        let screenshotPath: String?
        let ocrLines: [String]
        var xctestChildCount: Int
    }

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
        var evidence: FailureEvidence? = nil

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
    private var didCaptureInitialS1Window = false
    private var evidenceWriteErrors: [String] = []

    // MARK: - Test entry point

    func testLiveDesktopEmptyProjectJourney() throws {
        defer { app?.terminate() }
        do {
            try bootstrap()
            try verifyC1()
            try journey()
            writeResult(status: "passed", failure: nil)
        } catch let failure as JourneyFailure {
            let reported = enrichFailure(failure, app: app)
            writeResult(status: "failed", failure: reported)
            XCTFail("Stage \"\(reported.stage)\" failed: \(reported.message)")
        } catch {
            let failure = JourneyFailure(
                stage: stageName,
                detail: "unexpected error: \(error)",
                manualRequirement: nil,
                evidence: nil
            )
            let reported = enrichFailure(failure, app: app)
            writeResult(status: "failed", failure: reported)
            XCTFail("Stage \"\(reported.stage)\" failed: \(reported.message)")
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
        ], to: work.evidence.appendingPathComponent("xctest-handshake.json"), attachmentName: "bw-xctest-handshake")
        mark("Handshake: XCUITest started against the real packaged app")
    }

    private func mark(_ name: String) {
        stageName = name
        let line = "\(ISO8601DateFormatter().string(from: Date())) \(name)\n"
        print("[QA] \(line)", terminator: "")
        guard let evidence = work?.evidence else { return }
        let url = evidence.appendingPathComponent("xctest-milestones.txt")
        do {
            if FileManager.default.fileExists(atPath: url.path) {
                let handle = try FileHandle(forWritingTo: url)
                handle.seekToEndOfFile()
                handle.write(Data(line.utf8))
                try handle.close()
            } else {
                try line.write(to: url, atomically: true, encoding: .utf8)
            }
            let values = try? url.resourceValues(forKeys: [.fileSizeKey])
            guard let size = values?.fileSize, size > 0 else {
                logEvidenceWriteError("xctest-milestones.txt has no bytes after write")
                return
            }
        } catch {
            logEvidenceWriteError("xctest-milestones.txt: \(error as NSError)")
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
        // Preserve only the synthetic configuration window, before opening
        // the system picker or sending a message.
        do {
            try waitForText("模型配置", timeout: 60, app: app)
            try click("使用本机 OMP 配置", app: app)
            try fillConfiguration(
                label: "模型服务提供方",
                hint: "填写所用服务的名称",
                value: Scenario.provider,
                app: app
            )
            try fillConfiguration(
                label: "模型名称",
                hint: "填写所用模型的名称",
                value: Scenario.model,
                app: app
            )
            try click("我已了解并同意上述数据边界", app: app)
            try verifyPrivacyConsent(app)
            try click("保存配置", app: app)
            try waitForText("主管", timeout: 120, app: app)
        } catch {
            throw initialS1Failure(error, app: app)
        }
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
        var lastOCR = Date.distantPast
        var observed: VisibleWindowText?
        while Date() < deadline {
            if query.firstMatch.exists { return }
            if observed?.contains(needle) == true { return }
            // OCR reads only the foreground test app's own window, never the
            // desktop or another process, and at most once every two seconds.
            if Date().timeIntervalSince(lastOCR) >= 2, let text = observedText(app) {
                observed = text
                lastOCR = Date()
                if text.contains(needle) { return }
            }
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
            if clickObserved(label, app: app) { return }
            if attempt < 3 {
                let scroller = app.scrollViews.firstMatch
                if scroller.exists { scroller.scroll(byDeltaX: 0, deltaY: -320) }
                Thread.sleep(forTimeInterval: 0.4)
            }
        }
        throw JourneyFailure(
            stage: stageName,
            detail: "control \"\(label)\" was not observed in the foreground app window.",
            manualRequirement: "A human must click \"\(label)\" in the real app and continue the journey manually."
        )
    }

    // MARK: - Foreground-window OCR fallback

    /// Every OCR query observes the foreground test app's own window only.
    private func observedText(_ app: XCUIApplication) -> VisibleWindowText? {
        let window = app.windows.firstMatch
        guard app.state == .runningForeground, window.exists, window.isHittable else { return nil }
        // An early or blank frame can yield zero recognized lines; retry
        // deliberately instead of treating it as a missing label.
        var last: VisibleWindowText?
        for _ in 0..<3 {
            if let text = try? VisibleWindowText(window: window) {
                last = text
                if !text.lines().isEmpty { return text }
            }
            Thread.sleep(forTimeInterval: 0.4)
        }
        return last
    }

    private func clickObserved(_ label: String, app: XCUIApplication) -> Bool {
        guard let text = observedText(app), let point = text.point(for: label) else { return false }
        let window = app.windows.firstMatch
        guard window.exists, window.isHittable else { return false }
        window.coordinate(withNormalizedOffset: point).click()
        return true
    }

    private func fillConfiguration(label: String, hint: String, value: String, app: XCUIApplication) throws {
        let manual = "A human must type \(value) into the \(label) field of the real app."
        let predicate = NSPredicate(
            format: "label CONTAINS[c] %@ OR placeholderValue CONTAINS[c] %@ OR value CONTAINS[c] %@",
            label, hint, label
        )
        let exposed = app.textFields.matching(predicate).firstMatch
        if exposed.exists, exposed.isEnabled, exposed.isHittable {
            try fill(exposed, with: value)
            return
        }

        guard let text = observedText(app) else {
            throw JourneyFailure(
                stage: stageName,
                detail: "\(label) is not exposed to XCUITest and the foreground window could not be read.",
                manualRequirement: manual
            )
        }
        let window = app.windows.firstMatch
        guard window.exists, window.isHittable else {
            throw JourneyFailure(
                stage: stageName,
                detail: "the foreground app window is not hittable for an observed field click.",
                manualRequirement: manual
            )
        }
        if let hintPoint = text.point(for: hint) {
            window.coordinate(withNormalizedOffset: hintPoint).click()
        } else if let anchor = text.point(for: label) {
            // The field body sits just below its observed label; keep the
            // offset small and inside the window instead of clicking blindly.
            let candidate = CGVector(dx: anchor.dx, dy: min(0.96, anchor.dy + 0.014))
            guard candidate.dx > 0, candidate.dx < 1, candidate.dy > 0, candidate.dy < 1 else {
                throw JourneyFailure(
                    stage: stageName,
                    detail: "an anchored field location for \(label) fell outside the app window.",
                    manualRequirement: manual
                )
            }
            window.coordinate(withNormalizedOffset: candidate).click()
        } else {
            throw JourneyFailure(
                stage: stageName,
                detail: "neither \(label) nor \(hint) was recognized in the app window.",
                manualRequirement: manual
            )
        }
        app.typeKey("a", modifierFlags: [.command])
        app.typeText(value)

        let after = app.textFields.matching(predicate).firstMatch
        if after.exists, let observedValue = after.value as? String, !observedValue.contains(value) {
            throw JourneyFailure(
                stage: stageName,
                detail: "\(label) did not receive \(value) according to XCUITest.",
                manualRequirement: manual
            )
        }
    }

    private func verifyPrivacyConsent(_ app: XCUIApplication) throws {
        let checkbox = app.checkBoxes.firstMatch
        guard checkbox.exists else { return }
        let value = (checkbox.value as? String) ?? String(describing: checkbox.value ?? "")
        guard value == "1" || value.localizedCaseInsensitiveContains("true") else {
            throw JourneyFailure(
                stage: stageName,
                detail: "the privacy consent checkbox is not checked after the observed click.",
                manualRequirement: "A human must check the consent box and continue manually."
            )
        }
    }

    private func composerElement(_ app: XCUIApplication) -> XCUIElement? {
        let needle = "发消息"
        let predicate = NSPredicate(
            format: "placeholderValue CONTAINS[c] %@ OR label CONTAINS[c] %@ OR value CONTAINS[c] %@",
            needle, needle, needle
        )
        let candidates = app.textFields.matching(predicate).allElementsBoundByIndex
        return candidates.first { $0.exists && $0.isEnabled && $0.isHittable }
    }

    /// Only the initial S1 foreground window is recorded, before any system
    /// picker or other window can cover it. Later stages never write a PNG.
    private func initialS1Failure(_ error: Error, app: XCUIApplication) -> JourneyFailure {
        let base: JourneyFailure
        if let journeyFailure = error as? JourneyFailure {
            base = journeyFailure
        } else {
            base = JourneyFailure(
                stage: stageName,
                detail: "unexpected error: \(error)",
                manualRequirement: nil,
                evidence: nil
            )
        }
        var enriched = enrichFailure(base, app: app)
        guard !didCaptureInitialS1Window else { return enriched }
        didCaptureInitialS1Window = true

        let window = app.windows.firstMatch
        var screenshotPath: String?
        var lines: [String] = []
        if window.exists, window.isHittable {
            guard app.wait(for: .runningForeground, timeout: 2) else {
                logEvidenceWriteError("desktop-failure PNG skipped: the test app is not foreground")
                return enriched
            }
            if let png = try? VisibleWindowText.pngData(for: window), !png.isEmpty {
                // Direct file save and the named attachment are independent:
                // the runner extracts this attachment if the save is missing.
                addEvidenceAttachment(
                    png,
                    name: "desktop-failure",
                    uniformTypeIdentifier: "public.png"
                )
                if let work = work {
                    let url = work.evidence.appendingPathComponent("desktop-failure.png")
                    do {
                        try png.write(to: url, options: .atomic)
                        let values = try? url.resourceValues(forKeys: [.fileSizeKey])
                        if let size = values?.fileSize, size > 0 {
                            screenshotPath = url.path
                        } else {
                            logEvidenceWriteError("desktop-failure.png has no bytes after write")
                        }
                    } catch {
                        logEvidenceWriteError("desktop-failure.png: \(error as NSError)")
                    }
                }
            }
            if let text = try? VisibleWindowText(window: window) {
                lines = sanitizeOCRLines(text.lines(), work: work)
            }
        }
        enriched.evidence = FailureEvidence(
            screenshotPath: screenshotPath,
            ocrLines: lines,
            xctestChildCount: enriched.evidence?.xctestChildCount ?? app.descendants(matching: .any).count
        )
        return enriched
    }

    private func enrichFailure(_ failure: JourneyFailure, app: XCUIApplication?) -> JourneyFailure {
        var enriched = failure
        let count = app?.descendants(matching: .any).count ?? 0
        if var evidence = enriched.evidence {
            evidence.xctestChildCount = count
            enriched.evidence = evidence
        } else {
            enriched.evidence = FailureEvidence(
                screenshotPath: nil,
                ocrLines: [],
                xctestChildCount: count
            )
        }
        return enriched
    }

    /// Whitelisted static labels only: no typed values, paths or arbitrary text
    /// from the window can reach the stage result.
    private func sanitizeOCRLines(_ lines: [String], work: Work?) -> [String] {
        let safePhrases = [
            "模型配置", "使用本机 OMP 配置", "为此应用配置", "模型服务提供方",
            "填写所用服务的名称", "模型名称", "填写所用模型的名称", "隐私说明",
            "我已了解并同意上述数据边界", "保存配置", "主管", "发消息…", "发送",
            "选择项目目录", "确认设岗", "引用事项", "确认实施范围", "确认实施",
            "等待确认应用", "查看变更", "检查交付变更", "关闭", "确认应用到项目", "已应用",
        ]
        let dynamicValues = [
            Scenario.provider, Scenario.model, Scenario.owner, Scenario.projectName,
            Scenario.title, Scenario.readyMarker, Scenario.handoffMarker,
            work?.root.path, work?.project.path, work?.data.path, work?.home.path,
        ].compactMap { $0 }.filter { !$0.isEmpty }
        var result: [String] = []
        for raw in lines {
            let trimmed = String(raw.trimmingCharacters(in: .whitespacesAndNewlines).prefix(80))
            let folded = canonicalOCRLine(trimmed)
            guard safePhrases.contains(where: { canonicalOCRLine($0) == folded }) else { continue }
            var safe = trimmed
            for value in dynamicValues { safe = safe.replacingOccurrences(of: value, with: "<redacted>") }
            if !result.contains(safe) { result.append(safe) }
            if result.count == 8 { break }
        }
        return result
    }

    private func canonicalOCRLine(_ value: String) -> String {
        let folded = value
            .replacingOccurrences(of: "…", with: "...")
            .replacingOccurrences(of: "⋯", with: "...")
            .lowercased()
        return String(folded.filter { !$0.isWhitespace })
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
        let manual = "A human must send the prepared message in the real app."
        let prefix = String(text.trimmingCharacters(in: .whitespacesAndNewlines).prefix(20))
        let composer = composerElement(app)
        if let composer = composer {
            guard composer.isEnabled, composer.isHittable else {
                throw JourneyFailure(
                    stage: stageName,
                    detail: "composer text field is not interactive.",
                    manualRequirement: manual
                )
            }
            composer.click()
        } else {
            guard let observed = observedText(app) else {
                throw JourneyFailure(
                    stage: stageName,
                    detail: "composer is not exposed to XCUITest and the foreground window could not be read.",
                    manualRequirement: manual
                )
            }
            let window = app.windows.firstMatch
            guard window.exists, window.isHittable else {
                throw JourneyFailure(
                    stage: stageName,
                    detail: "the foreground app window is not hittable for an observed composer click.",
                    manualRequirement: manual
                )
            }
            if let hintPoint = observed.point(for: "发消息…") {
                window.coordinate(withNormalizedOffset: hintPoint).click()
            } else if let sendPoint = observed.point(for: "发送") {
                // The composer sits immediately left of the Send icon; keep
                // the derived input point inside the observed window.
                let aligned = CGVector(dx: max(0.06, sendPoint.dx - 0.07), dy: sendPoint.dy)
                guard aligned.dx > 0, aligned.dx < sendPoint.dx, aligned.dy > 0, aligned.dy < 1 else {
                    throw JourneyFailure(
                        stage: stageName,
                        detail: "the observed Send area has no safe composer location to the left.",
                        manualRequirement: manual
                    )
                }
                window.coordinate(withNormalizedOffset: aligned).click()
            } else {
                throw JourneyFailure(
                    stage: stageName,
                    detail: "neither the composer hint nor a Send control was observed in the app window.",
                    manualRequirement: manual
                )
            }
        }

        app.typeKey("a", modifierFlags: [.command])
        app.typeText(text)

        // No submit without observable draft state.
        var draftVisible = composer != nil
        if !draftVisible,
           let after = observedText(app),
           !prefix.isEmpty,
           after.contains(prefix) {
            draftVisible = true
        }
        guard draftVisible else {
            throw JourneyFailure(
                stage: stageName,
                detail: "composer draft was not observable after typing; refusing to submit.",
                manualRequirement: manual
            )
        }

        // composer.dart:73-86 sends on unmodified Return; the visible Send
        // control is icon-only, so the documented keyboard path is used.
        app.typeKey(.return, modifierFlags: [])

        // Proof of the posted prompt prefix is best-effort here; every caller
        // also waits for its marker or the next conversation state.
        _ = verifyPostedPrompt(prefix, app: app)
        if let marker = marker {
            try waitForText(marker, timeout: 150, app: app, scroll: true)
        }
    }

    private func verifyPostedPrompt(_ prefix: String, app: XCUIApplication) -> Bool {
        guard !prefix.isEmpty else { return false }
        let predicate = NSPredicate(format: "label CONTAINS[c] %@ OR value CONTAINS[c] %@", prefix, prefix)
        if app.descendants(matching: .any).matching(predicate).firstMatch.exists { return true }
        if let observed = observedText(app), observed.contains(prefix) { return true }
        return false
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

    // MARK: - Evidence write diagnostics

    private func logEvidenceWriteError(_ detail: String) {
        let message = "[QA] EVIDENCE WRITE ERROR: \(detail)"
        print(message)
        NSLog("%@", message)
        if evidenceWriteErrors.count < 8 {
            evidenceWriteErrors.append(String(detail.prefix(300)))
        }
    }

    private func addEvidenceAttachment(_ data: Data, name: String, uniformTypeIdentifier: String) {
        guard !data.isEmpty else { return }
        let attachment = XCTAttachment(data: data, uniformTypeIdentifier: uniformTypeIdentifier)
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }

    private func createDirectoryIfMissing(_ url: URL) throws {
        guard !isDirectory(url) else { return }
        do {
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        } catch {
            throw JourneyFailure(stage: "bootstrap", detail: "cannot create \(url.path): \(error)", manualRequirement: nil)
        }
    }

    private func writeJSON(_ payload: [String: Any], to url: URL, attachmentName: String? = nil) {
        let data: Data
        do {
            data = try JSONSerialization.data(withJSONObject: payload, options: [.sortedKeys])
        } catch {
            logEvidenceWriteError("JSON serialization for \(url.lastPathComponent): \(error as NSError)")
            return
        }
        do {
            try data.write(to: url, options: .atomic)
            let values = try? url.resourceValues(forKeys: [.fileSizeKey])
            guard let size = values?.fileSize, size > 0 else {
                logEvidenceWriteError("\(url.lastPathComponent) has no bytes after write")
                if let attachmentName = attachmentName {
                    addEvidenceAttachment(data, name: attachmentName, uniformTypeIdentifier: "public.json")
                }
                return
            }
        } catch {
            logEvidenceWriteError("\(url.lastPathComponent): \(error as NSError)")
            if let attachmentName = attachmentName {
                addEvidenceAttachment(data, name: attachmentName, uniformTypeIdentifier: "public.json")
            }
        }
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
            if let evidence = failure.evidence {
                payload["failureScreenshot"] = evidence.screenshotPath ?? "none"
                payload["ocrLines"] = evidence.ocrLines
                payload["xctestChildCount"] = evidence.xctestChildCount
            }
        }
        if !evidenceWriteErrors.isEmpty {
            payload["evidenceWriteErrors"] = Array(evidenceWriteErrors.suffix(4))
        }
        writeJSON(
            payload,
            to: work.evidence.appendingPathComponent("xctest-result.json"),
            attachmentName: "bw-xctest-result"
        )
    }
}
