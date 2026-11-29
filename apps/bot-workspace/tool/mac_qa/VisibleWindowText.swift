// In-memory Vision OCR over an XCTest window screenshot.
//
// This adapter reads the actual pixels of the observed native window and
// matches only text Vision really recognized; it never synthesizes labels,
// never writes screenshots to disk and never touches TCC/privacy settings.
//
// Apple references (verified against developer.apple.com):
// - Recognizing Text in Images: VNRecognizeTextRequest uses the accurate path
//   by default; Chinese (zh-Hans / zh-Hant) may be paired only with English,
//   and Vision does not support language correction for Chinese.
// - VNRecognizedText.boundingBox(for:) returns a VNRectangleObservation whose
//   box is normalized with a bottom-left origin, while
//   XCUIElement.coordinate(withNormalizedOffset:) uses a top-left origin.

import Foundation
import CoreGraphics
import ImageIO
import Vision
import XCTest

/// A screenshot/OCR failure; the journey reports `detail` at its own stage.
enum VisibleWindowTextError: Error, LocalizedError, CustomStringConvertible {
    case stageRoot(String)

    var stage: String { "root" }

    var description: String {
        switch self {
        case .stageRoot(let detail): return detail
        }
    }

    var errorDescription: String? { description }
}

@MainActor
struct VisibleWindowText {

    /// One run of text as observed by Vision, with candidates in ranked order.
    private struct RecognizedLine {
        let text: String
        /// Normalized rectangle in XCTest coordinates (origin top-left).
        let rect: CGRect
        let candidates: [Candidate]
    }

    private struct Candidate {
        let recognized: VNRecognizedText
        let canonical: Canonical
        let rank: Int
        let confidence: Float
    }

    /// Matching form of observed text: whitespace removed, full-width and CJK
    /// punctuation folded, ASCII lowercased. Offsets map each canonical scalar
    /// back to the source scalar so substring boxes come from real characters.
    private struct Canonical {
        let string: String
        let source: String
        let sourceScalarOffsets: [Int]

        func sourceRange(for range: Range<String.Index>) -> Range<String.Index>? {
            let scalars = string.unicodeScalars
            let from = scalars.distance(from: scalars.startIndex, to: range.lowerBound)
            let to = scalars.distance(from: scalars.startIndex, to: range.upperBound)
            guard from < to,
                  from < sourceScalarOffsets.count,
                  to <= sourceScalarOffsets.count else { return nil }
            let sourceScalars = source.unicodeScalars
            let lower = sourceScalars.index(
                sourceScalars.startIndex,
                offsetBy: sourceScalarOffsets[from]
            )
            let upper = sourceScalars.index(
                sourceScalars.startIndex,
                offsetBy: sourceScalarOffsets[to - 1] + 1
            )
            return lower..<upper
        }
    }

    private let observedLines: [RecognizedLine]

    /// PNG bytes of exactly the supplied element (never the whole screen),
    /// capped at `maxBytes` so evidence capture stays bounded and in memory.
    /// The caller decides whether and where to persist the failure artifact.
    static func pngData(for window: XCUIElement, maxBytes: Int = 20 * 1024 * 1024) throws -> Data {
        let data = window.screenshot().pngRepresentation
        guard !data.isEmpty else {
            throw VisibleWindowTextError.stageRoot("XCUIElement.screenshot() produced no PNG bytes.")
        }
        guard data.count <= maxBytes else {
            throw VisibleWindowTextError.stageRoot(
                "Window screenshot is \(data.count) bytes, above the \(maxBytes)-byte evidence cap."
            )
        }
        return data
    }

    init(window: XCUIElement) throws {
        let png = try Self.pngData(for: window)
        guard let source = CGImageSourceCreateWithData(png as CFData, nil),
              let image = CGImageSourceCreateImageAtIndex(source, 0, nil) else {
            throw VisibleWindowTextError.stageRoot(
                "Window screenshot PNG did not decode into a CGImage."
            )
        }

        let request = VNRecognizeTextRequest()
        request.recognitionLevel = .accurate
        // Apple: language correction is not supported for Chinese.
        request.usesLanguageCorrection = false
        // Apple: Chinese may be paired only with English; this UI is Chinese-first.
        request.recognitionLanguages = ["zh-Hans", "en-US"]
        if let supported = try? request.supportedRecognitionLanguages() {
            let missing = request.recognitionLanguages.filter { !supported.contains($0) }
            if !missing.isEmpty {
                throw VisibleWindowTextError.stageRoot(
                    "Vision does not support \(missing.joined(separator: ", ")) on this host "
                        + "(supported: \(supported.joined(separator: ", ")))."
                )
            }
        }
        do {
            try VNImageRequestHandler(cgImage: image, options: [:]).perform([request])
        } catch {
            throw VisibleWindowTextError.stageRoot("Vision text recognition could not run: \(error)")
        }

        var lines: [RecognizedLine] = []
        for observation in request.results ?? [] {
            let topCandidates = observation.topCandidates(3)
            guard let top = topCandidates.first else { continue }
            let candidates = topCandidates.enumerated().map { (rank, text) in
                Candidate(
                    recognized: text,
                    canonical: Self.canonicalize(text.string),
                    rank: rank,
                    confidence: text.confidence
                )
            }
            let fullRange = top.string.startIndex..<top.string.endIndex
            let box = try? top.boundingBox(for: fullRange)
            let visionRect = box?.boundingBox ?? observation.boundingBox
            guard let rect = Self.topLeftRect(visionRect) else { continue }
            lines.append(RecognizedLine(text: top.string, rect: rect, candidates: candidates))
        }
        // An early frame can contain no text; callers may retry and observe
        // zero lines instead of treating an unpainted window as an OCR error.
        self.observedLines = lines
    }

    /// Whether the string was actually present in the recognized window text.
    func contains(_ text: String) -> Bool {
        let needle = Self.canonicalize(text).string
        guard !needle.isEmpty else { return false }
        return observedLines.contains { line in
            line.candidates.contains { $0.canonical.string.contains(needle) }
        }
    }

    /// Normalized top-left offset of the observed text, suitable for
    /// `window.coordinate(withNormalizedOffset:)`. Returns nil when nothing
    /// recognized matches; a caller can then click the label's own position
    /// (e.g. a checkbox or radio attached to that label).
    func point(for text: String) -> CGVector? {
        let needle = Self.canonicalize(text)
        guard !needle.string.isEmpty else { return nil }

        // 1. Exact R0 (top candidate of an observed line).
        for line in observedLines {
            guard let top = line.candidates.first,
                  top.rank == 0,
                  top.canonical.string == needle.string,
                  let point = Self.point(in: line.rect) else { continue }
            return point
        }
        // 2. Exact match in a lower-ranked candidate of observed text.
        for line in observedLines {
            for candidate in line.candidates.dropFirst()
            where candidate.canonical.string == needle.string {
                if let point = Self.point(in: line.rect) { return point }
            }
        }
        // 3. Best safe in-window substring box from observed text only.
        var best: (rank: Int, confidence: Float, area: CGFloat, point: CGVector)?
        for line in observedLines {
            for candidate in line.candidates {
                guard let canonicalRange = candidate.canonical.string.range(of: needle.string),
                      let sourceRange = candidate.canonical.sourceRange(for: canonicalRange),
                      let box = try? candidate.recognized.boundingBox(for: sourceRange),
                      let rect = Self.topLeftRect(box.boundingBox),
                      let point = Self.point(in: rect) else { continue }
                let area = rect.width * rect.height
                let rank = candidate.rank
                let confidence = candidate.confidence
                if best == nil || Self.isBetter(
                    (rank: rank, confidence: confidence, area: area),
                    (rank: best!.rank, confidence: best!.confidence, area: best!.area)
                ) {
                    best = (rank, confidence, area, point)
                }
            }
        }
        return best?.point
    }

    /// Debug aid: top-ranked strings as actually recognized, in Vision order.
    func lines() -> [String] { observedLines.map(\.text) }

    // MARK: - Normalization and geometry

    private static func canonicalize(_ source: String) -> Canonical {
        var result = ""
        var offsets: [Int] = []
        var cursor = 0
        for scalar in source.unicodeScalars {
            if let value = mappedScalarValue(scalar),
               let mapped = Unicode.Scalar(value) {
                result.unicodeScalars.append(mapped)
                offsets.append(cursor)
            }
            cursor += 1
        }
        return Canonical(string: result, source: source, sourceScalarOffsets: offsets)
    }

    /// nil drops the scalar; otherwise one source scalar maps to one scalar.
    private static func mappedScalarValue(_ scalar: Unicode.Scalar) -> UInt32? {
        let value = scalar.value
        if CharacterSet.whitespacesAndNewlines.contains(scalar) { return nil }
        switch value {
        case 0xFF21...0xFF3A: return value - 0xFEE0 + 0x20 // full-width uppercase -> lowercase
        case 0xFF01...0xFF5E: return value - 0xFEE0 // full-width ASCII -> ASCII
        case 0x41...0x5A: return value + 0x20       // ASCII case fold
        case 0x3001: return 0x2C                    // 、 -> ,
        case 0x3002: return 0x2E                    // 。 -> .
        case 0x3010: return 0x5B                    // 【 -> [
        case 0x3011: return 0x5D                    // 】 -> ]
        case 0x300C, 0x300D, 0x300E, 0x300F: return 0x22 // 「」『』 -> "
        case 0x300A: return 0x3C                    // 《 -> <
        case 0x300B: return 0x3E                    // 》 -> >
        case 0x2013, 0x2014: return 0x2D            // en/em dash -> -
        case 0x2026, 0x00B7: return 0x2E            // … · -> .
        default: return value
        }
    }

    /// Vision boxes are normalized from the bottom-left; XCTest offsets are
    /// normalized from the top-left of the element frame. Clamp into the window.
    private static func topLeftRect(_ visionRect: CGRect) -> CGRect? {
        guard visionRect.width > 0, visionRect.height > 0,
              visionRect.origin.x.isFinite, visionRect.origin.y.isFinite else { return nil }
        let x = min(max(visionRect.origin.x, 0), 1)
        let y = min(max(1 - visionRect.origin.y - visionRect.height, 0), 1)
        let width = min(visionRect.width, 1 - x)
        let height = min(visionRect.height, 1 - y)
        guard width > 0, height > 0 else { return nil }
        return CGRect(x: x, y: y, width: width, height: height)
    }

    private static func point(in rect: CGRect) -> CGVector? {
        let dx = rect.origin.x + rect.width / 2
        let dy = rect.origin.y + rect.height / 2
        guard dx >= 0, dx <= 1, dy >= 0, dy <= 1 else { return nil }
        return CGVector(dx: dx, dy: dy)
    }

    /// Lower rank, higher confidence, then tighter box wins.
    private static func isBetter(
        _ a: (rank: Int, confidence: Float, area: CGFloat),
        _ b: (rank: Int, confidence: Float, area: CGFloat)
    ) -> Bool {
        if a.rank != b.rank { return a.rank < b.rank }
        if a.confidence != b.confidence { return a.confidence > b.confidence }
        return a.area < b.area
    }
}
