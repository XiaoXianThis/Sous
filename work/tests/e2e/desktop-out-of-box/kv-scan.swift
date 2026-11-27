import Foundation
import Vision

// Do not log recognized strings or secrets. The parent only receives text via
// its private pipe and discards it immediately after the leak check.
for path in CommandLine.arguments.dropFirst() {
    let request = VNRecognizeTextRequest()
    request.recognitionLevel = .accurate
    request.recognitionLanguages = ["en-US"]
    request.usesLanguageCorrection = false
    try VNImageRequestHandler(url: URL(fileURLWithPath: path)).perform([request])
    for row in request.results ?? [] {
        for candidate in row.topCandidates(2) {
            print(candidate.string)
        }
    }
}
