import PhotosUI
import Store
import SwiftUI
import Transcript
import Wire

/// The bar below a conversation. While something is asked it takes the
/// answer, otherwise a message.
struct ComposerBar: View {
    var ref: ConversationRef
    var model: any ConversationModel
    var dictation: Dictation
    @Environment(AppModel.self) private var app
    @Environment(\.verticalSizeClass) private var height
    @Environment(\.dynamicTypeSize) private var size
    @State private var writing = false

    var body: some View {
        VStack(spacing: 8) {
            if let r = model.state.requests.first {
                AnswerBar(ref: ref, request: r, form: app.form(ref, r), answering: model.answering, live: model.connection == .live, dictation: dictation)
                    .id(app.key(ref, r))
            } else {
                // Above the keyboard of an iPhone on its side, or with the
                // largest text, is room for the field alone.
                if height != .compact && !size.stacks || !writing { Waiting(ref: ref, model: model) }
                MessageField(ref: ref, model: model, dictation: dictation, writing: $writing)
            }
        }
        .padding(.horizontal, 16)
        .padding(.bottom, 8)
        .padding(.top, 6)
        // What is being said was meant for the field that was here.
        .onChange(of: model.state.requests.first.map { app.key(ref, $0) }) { dictation.stop() }
    }
}

/// The own words, or the reason, beside the button that sends.
struct AnswerBar: View {
    var ref: ConversationRef
    var request: OpenRequest
    @Binding var form: RequestForm
    var answering: Answering
    var live: Bool
    var dictation: Dictation
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @Environment(\.dynamicTypeSize) private var size
    @FocusState private var focused: Bool

    var body: some View {
        let answer = form.answer
        Group {
            if request.kind == .elicitation {
                let row = size.stacks ? AnyLayout(VStackLayout(spacing: 8)) : AnyLayout(HStackLayout(spacing: 8))
                row {
                    if form.canDecline {
                        Button { if let d = form.decline() { app.send(d, to: ref, request) } } label: { Text("Decline").frame(maxWidth: .infinity) }
                            .buttonStyle(.glass)
                    }
                    send(answer).frame(maxWidth: .infinity)
                }
            } else if form.takesWords || form.takesReason && request.kind == .approval {
                if size.stacks {
                    // The field needs the room until there is something to
                    // send.
                    VStack(spacing: 8) { if ready(answer, form.next != nil) || answering == .sending { send(answer) }; field(request.kind == .approval ? "Reason to deny" : "Your words") }
                } else {
                    HStack(alignment: .bottom, spacing: 8) { field(own); send(answer).fixedSize() }
                }
            } else {
                send(answer)
            }
        }
        .controlSize(.large)
        .disabled(!live || answering == .sending)
        .onReceive(NotificationCenter.default.publisher(for: .writeMessage)) { if nav.isMeant(by: $0) { focus($focused) } }
    }

    /// Words beside an approval are the reason of a refusal.
    private var words: Binding<String> { request.kind == .approval ? $form.reason : $form.ownWords }

    private var own: String { request.kind == .approval ? "Deny with a reason" : nav.wide ? "Or answer in your own words" : "Or write your own" }

    private func field(_ prompt: String) -> some View {
        HStack(alignment: .bottom, spacing: 0) {
            TextField(prompt, text: words, prompt: Text(prompt).foregroundStyle(Color.muted), axis: .vertical).lineLimit(1...6).focused($focused).padding(.vertical, 13).padding(.leading, 18)
                .accessibilityLabel(Text(own), isEnabled: size.stacks)
            MicButton(dictation: dictation, text: words)
        }
        .glassEffect(.regular.interactive(), in: .rect(cornerRadius: 25))
    }

    @ViewBuilder private func send(_ answer: Answer?) -> some View {
        let more = form.next != nil, on = ready(answer, more), again = form.again(answering)
        let button = Button {
            dictation.stop()
            if let again { app.send(again, to: ref, request) } else if more { form.goOn() } else if let answer { app.send(answer, to: ref, request) }
        } label: {
            Group {
                if answering == .sending { HStack(spacing: 8) { ProgressView(); Text("Sending") } } else { Text(again != nil ? "Send Again" : more ? "Next" : "Answer") }
            }
            .fontWeight(.semibold)
            .foregroundStyle(on ? Color.onFill : .muted)
            .frame(maxWidth: .infinity, minHeight: 18) // as high as the field beside it
        }
        // Orange only once there is something to send.
        if on { button.buttonStyle(.glassProminent).tint(.signal) } else { button.buttonStyle(.glass).disabled(true) }
    }

    private func ready(_ answer: Answer?, _ more: Bool) -> Bool { form.again(answering) != nil || (more ? form.isAnswered : answer != nil) }
}

/// What the agent gets next, in sight above the field: steered into this
/// turn, or queued for the one after it.
struct Waiting: View {
    var ref: ConversationRef
    var model: any ConversationModel
    @Environment(AppModel.self) private var app

    var body: some View {
        let steered = model.outbox.filter { $0.steer && !$0.step.asks }, queued = model.state.queue
        if !steered.isEmpty || !queued.isEmpty {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(steered) { row(.working, $0.text, "steered") }
                ForEach(queued, id: \.ref) { q in
                    Menu {
                        Button("Edit", systemImage: "pencil") { take(q, keep: true) }
                        Button("Delete", systemImage: "trash", role: .destructive) { take(q, keep: false) }
                    } label: { row(.idle, q.text, "queued") }
                }
            }
            .padding(.horizontal, -4)
        }
    }

    private func row(_ mark: Mark, _ text: String, _ tag: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 13) {
            MarkView(mark: mark).alignmentGuide(.firstTextBaseline) { $0[VerticalAlignment.center] + 5 }
            Text(verbatim: text).font(.subheadline).foregroundStyle(Color.ink).lineLimit(2).multilineTextAlignment(.leading)
            Spacer(minLength: 0)
            Text(tag).quiet(.footnote)
        }
        .padding(.horizontal, 5)
        .frame(minHeight: tag == "queued" ? 44 : 36)
        .contentShape(.rect)
        .accessibilityElement(children: .combine)
    }

    private func take(_ q: Queued, keep: Bool) {
        Task {
            if keep { await app.edit(q, of: ref) } else { await app.trying("The message was not deleted") { _ = try await model.unqueue(q.ref) } }
        }
    }
}

/// The field for a message. At rest it is one line; with something in it, it
/// shows its photos and the button that sends.
struct MessageField: View {
    var ref: ConversationRef
    var model: any ConversationModel
    var dictation: Dictation
    @Binding var writing: Bool
    @Environment(\.verticalSizeClass) private var height
    @Environment(\.dynamicTypeSize) private var size
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @FocusState private var focused: Bool
    @State private var picks: [PhotosPickerItem] = []
    @State private var picking = false
    @State private var camera = false

    var body: some View {
        let draft = app.draft(ref)
        let open = focused || !draft.wrappedValue.isEmpty
        let takesPhotos = app.can(ref.machine, ImagePut.type)
        // All in one row on an iPhone on its side.
        let row = open && height == .compact
        HStack(alignment: .bottom, spacing: 8) {
            if !open, takesPhotos {
                Menu { photoButtons } label: { Image(systemName: "plus").font(.title3.weight(.medium)).frame(width: 48, height: 48).glyph() }
                    .glassEffect(.regular.interactive(), in: .circle)
                    .accessibilityLabel("Add a Photo")
            }
            VStack(alignment: .leading, spacing: 0) {
                if !row, !draft.wrappedValue.photos.isEmpty { PhotoStrip(photos: draft.photos).padding(.top, 12).padding(.horizontal, 14) }
                HStack(alignment: .bottom, spacing: 0) {
                    if row, !draft.wrappedValue.photos.isEmpty { PhotoStrip(photos: draft.photos, side: 40).padding(.leading, 8).padding(.bottom, 5).frame(maxWidth: 150).fixedSize(horizontal: draft.wrappedValue.photos.count < 3, vertical: true) }
                    TextField(prompt, text: draft.text, prompt: Text(prompt).foregroundStyle(Color.muted), axis: .vertical)
                        .lineLimit(1...(row ? 2 : 8))
                        .focused($focused)
                        .padding(.vertical, 13)
                        .padding(.leading, 18)
                        .padding(.trailing, open ? 18 : 0)
                        .accessibilityLabel(Text(wholePrompt), isEnabled: size.stacks)
                    if !open { MicButton(dictation: dictation, text: draft.text) }
                    if row { buttons(draft, takesPhotos).padding(.trailing, 4).padding(.bottom, 2) }
                }
                if open, !row { buttons(draft, takesPhotos).padding(.horizontal, 8).padding(.bottom, 6) }
            }
            .glassEffect(.regular.interactive(), in: .rect(cornerRadius: 24))
        }
        .onChange(of: focused) { writing = focused }
        .photosPicker(isPresented: $picking, selection: $picks, maxSelectionCount: 8, matching: .images)
        .onChange(of: picks) {
            let new = picks
            picks = []
            Task { for p in new { if let d = try? await p.loadTransferable(type: Data.self), let photo = await Photo.converted(d) { draft.wrappedValue.photos.append(photo) } } }
        }
        .fullScreenCover(isPresented: $camera) {
            CameraView { d in Task { if let p = await Photo.converted(d) { draft.wrappedValue.photos.append(p) } } }.ignoresSafeArea()
        }
        .onReceive(NotificationCenter.default.publisher(for: .writeMessage)) { if nav.isMeant(by: $0) { focus($focused) } }
        .onReceive(NotificationCenter.default.publisher(for: .sendMessage)) { if nav.isMeant(by: $0), let how = $0.userInfo?["how"] as? Delivering { send(how, draft); focus($focused) } }
    }

    private func buttons(_ draft: Binding<AppModel.Draft>, _ takesPhotos: Bool) -> some View {
        HStack(spacing: 0) {
            if takesPhotos {
                Menu { photoButtons } label: { Image(systemName: "plus").font(.title3).frame(width: 44, height: 44).glyph() }.accessibilityLabel("Add a Photo")
                if height != .compact { Button { camera = true } label: { Image(systemName: "camera").font(.body).frame(width: 44, height: 44).glyph() }.accessibilityLabel("Take a Photo") }
            }
            if dictation.isOn { MicButton(dictation: dictation, text: draft.text) }
            if height != .compact { Spacer() }
            SendButton(steers: model.state.status == .working && model.connection == .live, empty: draft.wrappedValue.isEmpty) { send($0, draft) }
        }
    }

    @ViewBuilder private var photoButtons: some View {
        Button("Choose Photos", systemImage: "photo.on.rectangle") { picking = true }
        if UIImagePickerController.isSourceTypeAvailable(.camera) { Button("Take a Photo", systemImage: "camera") { camera = true } }
    }

    private var prompt: String {
        // One line, also at the largest sizes.
        if size.stacks { return model.connection == .ended ? "Resume" : model.state.status == .working ? "Queue" : "Message" }
        return wholePrompt
    }

    private var wholePrompt: String {
        if model.connection == .ended { return "Resume with a message" }
        return model.state.status == .working ? "Queue a message" : "Write a message"
    }

    private func send(_ how: Delivering, _ draft: Binding<AppModel.Draft>) {
        dictation.stop()
        let d = draft.wrappedValue
        guard !d.isEmpty else { return }
        model.send(d.text.trimmingCharacters(in: .whitespacesAndNewlines), photos: d.photos, delivery: how)
        app.sent(ref)
        draft.wrappedValue = .init()
    }
}

/// Puts the cursor into a field. SwiftUI may believe that it is there while
/// a terminal has taken the keys: then it has to leave first.
@MainActor
private func focus(_ on: FocusState<Bool>.Binding) {
    on.wrappedValue = false
    Task { on.wrappedValue = true }
}

extension Notification.Name {
    /// The menu bar of an iPad puts the cursor into the field of the window
    /// that is its object, or of all.
    static let writeMessage = Notification.Name("writeMessage")
    /// Sends what is in that field; `how` is a Delivering.
    static let sendMessage = Notification.Name("sendMessage")
}

/// Sends after this turn; held, it offers to send into it.
struct SendButton: View {
    var steers: Bool
    var empty: Bool
    var send: (Delivering) -> Void

    var body: some View {
        Group {
            if steers {
                Menu {
                    Button("After this turn", systemImage: "clock") { send(.queue) }
                    Button("Into this turn", systemImage: "arrow.turn.up.right") { send(.steer) }
                } label: { face } primaryAction: { send(.queue) }
            } else {
                Button { send(.queue) } label: { face }
            }
        }
        .buttonStyle(.plain)
        .contentShape(.hoverEffect, .circle).hoverEffect(.highlight)
        .disabled(empty)
        .accessibilityLabel("Send")
        .accessibilityHint(steers ? "After this turn. Touch and hold to send into it." : "")
    }

    private var face: some View {
        Image(systemName: "arrow.up").font(.body.weight(.bold)).foregroundStyle(empty ? Color.muted : .ground).frame(width: 34, height: 34).glyph()
            .background(empty ? Color.raised : .ink, in: .circle).frame(width: 44, height: 44).contentShape(.rect)
    }
}

struct PhotoStrip: View {
    @Binding var photos: [Photo]
    var side: CGFloat = 64

    var body: some View {
        ScrollView(.horizontal) {
            HStack(spacing: 10) {
                ForEach(photos) { p in
                    if let i = UIImage(data: p.data) {
                        Image(uiImage: i).resizable().scaledToFill().frame(width: side, height: side).clipShape(.rect(cornerRadius: side > 50 ? 12 : 8))
                            .accessibilityLabel("Photo")
                            .overlay(alignment: .topTrailing) {
                                Button { photos.removeAll { $0.id == p.id } } label: {
                                    Image(systemName: "xmark").font(.caption2.weight(.bold)).foregroundStyle(Color.ground).frame(width: 22, height: 22).glyph().background(Color.ink, in: .circle)
                                        .frame(width: 44, height: 44).contentShape(.rect)
                                }
                                .buttonStyle(.plain).contentShape(.hoverEffect, .circle).hoverEffect(.highlight).offset(x: 15, y: -15).accessibilityLabel("Remove the photo")
                            }
                    }
                }
            }
            .padding(.top, side > 50 ? 6 : 0).padding(.trailing, 14)
        }
        .scrollIndicators(.hidden)
        .scrollClipDisabled()
    }
}

/// Speaks into a field: on this device, never on a server.
struct MicButton: View {
    var dictation: Dictation
    @Binding var text: String

    var body: some View {
        Button { dictation.toggle(into: $text) } label: {
            Image(systemName: dictation.isOn ? "mic.fill" : "mic").font(.body).foregroundStyle(dictation.isOn ? Color.moving : .ink).frame(width: 48, height: 48).glyph().contentShape(.rect)
        }
        .buttonStyle(.plain)
        .contentShape(.hoverEffect, .circle).hoverEffect(.highlight)
        .accessibilityLabel(dictation.isOn ? "Stop Listening" : "Dictate")
    }
}
