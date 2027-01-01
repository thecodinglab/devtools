import AVFoundation
import Observation
import Speech
import SwiftUI

/// Speech into a text field, recognised on this device: what is said about
/// the user's code goes to no server. Without a recogniser that works on the
/// device there is none at all.
@MainActor
@Observable
final class Dictation {
    private(set) var isOn = false
    /// Why it did not start. `.saysWhy(of:)` shows it and takes it away.
    var trouble: Trouble?

    struct Trouble: Equatable {
        var text: String
        /// The way out is in Settings.
        var inSettings = false
    }

    @ObservationIgnored private var engine: AVAudioEngine?
    @ObservationIgnored private var task: SFSpeechRecognitionTask?
    @ObservationIgnored private var request: SFSpeechAudioBufferRecognitionRequest?

    func toggle(into text: Binding<String>) {
        if isOn { stop() } else { Task { await start(text) } }
    }

    private func start(_ text: Binding<String>) async {
        trouble = nil
        guard await Self.mayListen() else {
            trouble = .init(text: "Allow the microphone and speech recognition for devtools in Settings.", inSettings: true)
            return
        }
        guard let recognizer = SFSpeechRecognizer(), recognizer.isAvailable, recognizer.supportsOnDeviceRecognition else {
            trouble = .init(text: "This \(thisDevice) cannot recognise speech in your language by itself.")
            return
        }
        let request = SFSpeechAudioBufferRecognitionRequest(), engine = AVAudioEngine()
        request.requiresOnDeviceRecognition = true
        request.addsPunctuation = true
        do {
            let session = AVAudioSession.sharedInstance()
            try session.setCategory(.record, mode: .measurement, options: .duckOthers)
            try session.setActive(true)
            Self.tap(engine, request)
            engine.prepare()
            try engine.start()
        } catch {
            trouble = .init(text: "The microphone could not be used.")
            return
        }
        self.engine = engine
        self.request = request
        isOn = true
        var mine = text.wrappedValue
        let before = mine.isEmpty || mine.last?.isWhitespace == true ? mine : mine + " "
        task = Self.recognize(recognizer, request) { [weak self] words, ended in
            guard let self, self.request === request else { return }
            // Each word heard puts the whole text anew. Once somebody else
            // wrote there, by hand or with a message that was taken back,
            // that would undo it.
            guard text.wrappedValue == mine else { return self.stop() }
            if let words { mine = before + words; text.wrappedValue = mine }
            if ended { self.stop() }
        }
    }

    func stop() {
        guard isOn else { return }
        isOn = false
        engine?.inputNode.removeTap(onBus: 0)
        engine?.stop()
        request?.endAudio()
        task?.finish()
        engine = nil
        request = nil
        task = nil
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
    }

    // The callbacks come on threads of the system.

    private nonisolated static func mayListen() async -> Bool {
        guard await AVAudioApplication.requestRecordPermission() else { return false }
        return await withCheckedContinuation { c in SFSpeechRecognizer.requestAuthorization { c.resume(returning: $0 == .authorized) } }
    }

    private nonisolated static func tap(_ engine: AVAudioEngine, _ request: SFSpeechAudioBufferRecognitionRequest) {
        nonisolated(unsafe) let request = request
        let node = engine.inputNode
        node.installTap(onBus: 0, bufferSize: 1024, format: node.outputFormat(forBus: 0)) { buffer, _ in request.append(buffer) }
    }

    private nonisolated static func recognize(
        _ r: SFSpeechRecognizer, _ request: SFSpeechAudioBufferRecognitionRequest, _ heard: @escaping @MainActor (String?, Bool) -> Void
    ) -> SFSpeechRecognitionTask {
        r.recognitionTask(with: request) { result, error in
            let words = result?.bestTranscription.formattedString, ended = error != nil || result?.isFinal == true
            Task { @MainActor in heard(words, ended) }
        }
    }
}

extension View {
    /// Says why dictation did not start, on the screen with its button.
    func saysWhy(of dictation: Dictation) -> some View { modifier(DictationTrouble(dictation: dictation)) }
}

private struct DictationTrouble: ViewModifier {
    @Bindable var dictation: Dictation

    func body(content: Content) -> some View {
        content.alert("Dictation did not start", isPresented: Binding { dictation.trouble != nil } set: { if !$0 { dictation.trouble = nil } }, presenting: dictation.trouble) { t in
            if t.inSettings, let u = URL(string: UIApplication.openSettingsURLString) {
                Button("Open Settings") { UIApplication.shared.open(u) }
                Button("Not Now", role: .cancel) {}
            } else {
                Button("OK", role: .cancel) {}
            }
        } message: { Text(verbatim: $0.text) }
    }
}
