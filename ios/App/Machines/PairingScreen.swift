import Link
import Store
import SwiftUI
import Transcript
import Wire

/// Connects a machine: its code by camera or as text, three words to
/// compare, and what to do when the phone is lost, while it is not.
struct PairingScreen: View {
    /// There is no machine yet, so there is nothing to go back to.
    var first: Bool
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.dismiss) private var dismiss

    enum Step: Equatable { case code, reaching(String), words(String, [String], Date), paired(String) }
    @State private var step = Step.code
    @State private var problem = ""
    @State private var pairing: (any Pairing)?
    @State private var copied = false
    @State private var work: Task<Void, Never>?
    @State private var denied = false
    /// The app was put away while it waited, and needs Face ID to find out
    /// what the machine said: why it has none.
    @State private var paused = ""
    /// Face ID is asked before a code that was pasted is taken.
    @State private var asking = false
    @Environment(\.verticalSizeClass) private var height
    @Environment(\.dynamicTypeSize) private var size
    @Environment(\.scenePhase) private var phase

    var body: some View {
        Group {
            switch step {
            case .code: code
            case .reaching(let m): reaching(m)
            case .words(let m, let words, let until): check(m, words, until)
            case .paired(let m): paired(m)
            }
        }
        .background(Color.ground.ignoresSafeArea())
        .interactiveDismissDisabled(step != .code)
        // The user walks over to the machine and looks at the words here.
        .onChange(of: isWaiting, initial: true) { UIApplication.shared.isIdleTimerDisabled = isWaiting }
        .onDisappear { UIApplication.shared.isIdleTimerDisabled = false; work?.cancel(); if case .paired = step {} else { let p = pairing; Task { await p?.cancel() } } }
        #if DEBUG
            .task { if let s = DemoStage.pairing { step = s } }
        #endif
    }

    private var isWaiting: Bool {
        switch step {
        case .reaching, .words: true
        case .code, .paired: false
        }
    }

    // The code.

    private static let dark = Color(red: 0.13, green: 0.14, blue: 0.17)

    @ViewBuilder private var code: some View {
        if height == .compact {
            // On its side there is no height for both.
            HStack(spacing: 0) {
                scanner.containerRelativeFrame(.horizontal) { w, _ in w * 0.42 }.ignoresSafeArea()
                card.background(Color.ground.ignoresSafeArea())
            }
            .background(Self.dark.ignoresSafeArea())
        } else {
            card
                .background { UnevenRoundedRectangle(topLeadingRadius: 32, topTrailingRadius: 32).fill(Color.ground).ignoresSafeArea(edges: .bottom) }
                .safeAreaInset(edge: .top, spacing: -32) {
                    scanner.containerRelativeFrame(.vertical) { h, _ in h * 0.46 }.ignoresSafeArea(edges: .top)
                }
                .background(Self.dark.ignoresSafeArea())
        }
    }

    private var scanner: some View {
        Scanner(found: { got($0) }, denied: $denied)
            .overlay(alignment: .topLeading) {
                if !first { Button("Close", systemImage: "xmark") { dismiss() }.labelStyle(.iconOnly).font(.title3.weight(.medium)).frame(width: 44, height: 44).glyph().glassEffect(.regular.interactive(), in: .circle).padding(16).safeAreaPadding([.top, .leading]) }
            }
    }

    private var card: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 14) {
                Text("Connect a machine").headline(26).accessibilityAddTraits(.isHeader)
                Text("On the machine, in any terminal, run")
                CommandBox(text: "devtools pair \(thisDevice.lowercased())")
                Text("and point the camera at the code it shows. This \(thisDevice) needs to reach that machine over ssh, at home or through a VPN.")
                if denied {
                    Text("The camera is off for devtools. Allow it in Settings, or paste the code.").quiet(.body)
                    Button("Open Settings") { if let u = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(u) } }.buttonStyle(.small)
                } else if !Scanner.hasCamera, size.stacks {
                    Text("No camera here. Paste the code.").quiet(.body)
                }
                if !problem.isEmpty { Text(verbatim: problem).foregroundStyle(Color.fault) }
                VStack(spacing: 4) {
                    Button("Paste the Pairing Code") { got(UIPasteboard.general.string ?? "") }.buttonStyle(.quiet)
                    Button(copied ? "Public Key Copied" : "Copy This \(thisDevice)’s Public Key") { copyKey() }.buttonStyle(.bare)
                }
                .padding(.top, 6)
                if copied {
                    Text("On the machine, run").quiet()
                    CommandBox(text: "devtools pair --key", copies: false)
                    Text("with the key behind it. Then paste the code it answers with.").quiet()
                }
            }
            .padding(24)
            .frame(maxWidth: 560)
            .frame(maxWidth: .infinity)
        }
        .scrollBounceBehavior(.basedOnSize)
    }

    /// A code of `devtools pair`, scanned or pasted, or the answer of
    /// `devtools pair --key`.
    private func got(_ raw: String) {
        let text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard step == .code, !asking, !text.isEmpty else {
            if step == .code, !asking { problem = "There is no code on the clipboard." }
            return
        }
        problem = ""
        if text.hasPrefix("devtools-machine-1.") {
            do {
                let m = try (pairing ?? app.source.pair()).manual(machineCode: text)
                asking = true
                work = Task {
                    defer { asking = false }
                    // Without a face nothing of it is kept, and the code can
                    // be pasted again.
                    do { try await app.lock.prepare(); try keep(m) } catch { if !Task.isCancelled { problem = Self.say(error) } }
                }
            } catch { problem = Self.say(error) }
            return
        }
        let read: PairingCode
        do { read = try PairingCode(text) } catch { problem = "That is not a code of devtools pair, or it was cut."; return }
        pairing = nil
        step = .reaching(read.machine)
        work = Task {
            do {
                try await app.lock.prepare(renewing: true)
                try Task.checkCancellation()
                // Not before: it takes the keys as they are now.
                let p = app.source.pair()
                pairing = p
                let words = try await p.begin(code: text, deviceName: deviceName(UIDevice.current.name))
                step = .words(read.machine, words, read.expires)
                let m = try await answer(to: p)
                while true { do { try keep(m); break } catch LinkError.locked { try await prove() } }
            } catch {
                guard !Task.isCancelled else { return }
                await pairing?.cancel()
                problem = Self.say(error)
                step = .code
            }
        }
    }

    /// Waits for the yes or no of the machine. An app that is put away
    /// loses the connection and the key with it; the machine may have said
    /// yes by then, which the key finds out once the user is back.
    private func answer(to p: any Pairing) async throws -> PairedMachine {
        while true {
            do { return try await p.finish() } catch LinkError.locked { try await prove() }
        }
    }

    /// Asks for the face again, as often as the user wants to go on.
    private func prove() async throws {
        while true {
            // First the lock of the app itself, which asks when there are
            // machines already.
            while app.lock.state != .open || phase != .active { try await Task.sleep(for: .milliseconds(200)) }
            do {
                try await app.lock.prepare()
                paused = ""
                return
            } catch { paused = Self.say(error) }
            while !paused.isEmpty { try await Task.sleep(for: .milliseconds(200)) }
        }
    }

    /// The machine is one of the user's from here on. Throws
    /// `LinkError.locked` when the face has yet to be proven, and keeps
    /// nothing then.
    private func keep(_ m: PairedMachine) throws {
        let was = nav.pairing
        nav.pairing = first
        do { try app.add(m) } catch { nav.pairing = was; throw error }
        step = .paired(m.name)
    }

    private func copyKey() {
        Task {
            do {
                try await app.lock.prepare(renewing: true)
                let p = app.source.pair()
                pairing = p
                UIPasteboard.general.string = try await p.keysCode(deviceName: deviceName(UIDevice.current.name))
                copied = true
                problem = ""
            } catch { problem = Self.say(error) }
        }
    }

    private static func say(_ e: any Error) -> String {
        if let u = e as? UnlockError { return u.words }
        if case LinkError.refused(let code, let text) = e {
            switch code {
            case "expired": return "The code has expired. Run devtools pair again."
            case "declined", "denied": return "It was declined on the machine. Nothing was let in."
            default: return text.isEmpty ? Say.error(e) : text
            }
        }
        return Say.error(e)
    }

    // The words.

    private func reaching(_ m: String) -> some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("Reaching \(m)").headline(26)
            HStack(spacing: 10) { ProgressView(); Text("Over ssh, at the addresses in the code.").quiet(.body) }
            Spacer()
            cancel
        }
        .padding(24).padding(.top, 40).frame(maxWidth: 560)
    }

    private func check(_ m: String, _ words: [String], _ until: Date) -> some View {
        VStack(spacing: 0) {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    VStack(alignment: .leading, spacing: 12) {
                        Text("Confirm on \(m)").headline(26).accessibilityAddTraits(.isHeader)
                        Text("\(m) shows three words and asks whether they match. If they differ, choose No there.").quiet(.body)
                        VStack(alignment: .leading, spacing: 10) { ForEach(words, id: \.self) { Text(verbatim: $0).font(.title.weight(.semibold)) } }
                            .padding(20).frame(maxWidth: .infinity, alignment: .leading).background(Color.raised, in: .rect(cornerRadius: 22))
                            .accessibilityElement(children: .ignore).accessibilityLabel(words.joined(separator: ", "))
                    }
                    .padding(.horizontal, 20)
                    .padding(.bottom, 18)
                    LineRow(mark: .done, down: .rail) { Text("Reached \(m), and it is the machine in the code").foregroundStyle(Color.ink) }
                    LineRow(mark: .done, up: .rail, down: .dashed) { Text("Made a key that cannot leave this \(thisDevice)").foregroundStyle(Color.ink) }
                    LineRow(mark: .unknown, up: .dashed) {
                        VStack(alignment: .leading, spacing: 1) {
                            if paused.isEmpty {
                                Text("Waiting for you at \(m)").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                                Text("It then lets this key in, for devtools only. The code expires \(expiry(until)).").quiet()
                            } else {
                                Text("Not known yet").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                                Text("You left the app, which ended the connection. \(Biometry.name) lets it ask \(m) how it went.").quiet()
                                Button("Go On") { paused = "" }.buttonStyle(.small).padding(.top, 6)
                            }
                        }
                    }
                }
                .padding(.top, 48)
                .frame(maxWidth: 560)
                .frame(maxWidth: .infinity)
            }
            cancel.padding(24).frame(maxWidth: 560)
        }
    }

    private func expiry(_ d: Date) -> String {
        let s = d.timeIntervalSince(app.now)
        return s < 60 ? "in less than a minute" : "in \(Words.count(Int((s / 60).rounded()), "minute"))"
    }

    private var cancel: some View {
        Button("Cancel") {
            work?.cancel()
            let p = pairing
            pairing = nil
            paused = ""
            Task { await p?.cancel() }
            step = .code
        }
        .buttonStyle(.quiet)
    }

    // Before it is needed.

    private func paired(_ m: String) -> some View {
        let device = thisDevice.lowercased()
        return VStack(spacing: 0) {
            ScrollView {
                VStack(alignment: .leading, spacing: 0) {
                    VStack(alignment: .leading, spacing: 12) {
                        Text("\(m) lets you in").headline(26).accessibilityAddTraits(.isHeader)
                        Text("This \(thisDevice) can now do on \(m) whatever you can. Read this while you still have it.").quiet(.body)
                    }
                    .padding(.horizontal, 20).padding(.bottom, 14)
                    LineRow(mark: .said, down: .rail) {
                        VStack(alignment: .leading, spacing: 4) {
                            Text("If you lose this \(thisDevice)").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                            Text("Run this on any of your machines, then remove it from your VPN:").quiet()
                            CommandBox(text: "devtools pair remove \(device) \\\n  --machines").padding(.top, 4)
                        }
                    }
                    LineRow(mark: .said, up: .rail) {
                        VStack(alignment: .leading, spacing: 2) {
                            Text("If it was unlocked in other hands").font(.body.weight(.semibold)).foregroundStyle(Color.ink)
                            Text("Treat the machines as opened. Removing the \(thisDevice) does not undo what was run.").quiet()
                        }
                    }
                    VStack(alignment: .leading, spacing: 4) {
                        Text("Hear from your agents").font(.title3.weight(.semibold)).accessibilityAddTraits(.isHeader)
                        Text("A notification when one needs you or fails. It names the project, not the question.").quiet(.body)
                    }
                    .padding(.horizontal, 20).padding(.top, 22)
                }
                .padding(.top, 48)
                .frame(maxWidth: 560)
                .frame(maxWidth: .infinity)
            }
            Button("Continue") { Task { _ = await app.lock.asked { await Pushes.shared.ask() }; nav.pairing = false; if !first { dismiss() } } }
                .buttonStyle(.ink).padding(24).frame(maxWidth: 560)
        }
    }
}
