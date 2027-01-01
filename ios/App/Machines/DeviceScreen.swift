import Store
import SwiftUI
import Transcript
import Wire

/// This phone: what it is told, whether that arrives, and its key.
struct DeviceScreen: View {
    @Environment(AppModel.self) private var app
    @Environment(\.dynamicTypeSize) private var size
    @State private var status: [String: PushStatus.Reply] = [:]
    @State private var testing: Set<String> = []
    /// Counts the times the switch could not be turned, which then is drawn
    /// as it is and not as the finger left it.
    @State private var refused = 0

    var body: some View {
        List {
            if app.isSilent {
                Section {
                    Button("Allow Notifications") { app.allowNotifications() }
                } footer: { Foot("Off now. Without them you hear of nothing while the app is closed.") }
            }
            Section {
                Told("Needs you")
                Told("Fails")
                Told("Is done, if you follow it")
            } header: { Head("You are notified when an agent") } footer: { Foot("Follow is in the menu of each conversation. While you are at a machine, the machine waits a minute before it notifies.") }
            Section {
                Toggle("Show questions on the Lock Screen", isOn: questions).tint(.switchOn).id(refused)
            } footer: { Foot(app.source.notifications.showsQuestions ? "Anyone who sees the Lock Screen can read them." : "Off, a notification names the project only.") }
            Section {
                ForEach(app.source.machines) { m in delivery(m) }
            } header: { Head("Delivery") }
            Section {
                Fact("Let in by", Words.count(app.source.machines.count, "machine"))
            } header: { Head("Key") } footer: { Foot("Works only with \(Biometry.name). If you set up \(Biometry.name) again, pair this \(thisDevice) again.") }
        }
        .grouped()
        .navigationTitle("This \(thisDevice)").toolbarTitleDisplayMode(.inline)
        .task { await look() }
    }

    /// One of the reasons. They cannot be turned off one by one, so they are
    /// no switches.
    private struct Told: View {
        var text: String
        init(_ t: String) { text = t }
        var body: some View {
            HStack { Text(text); Spacer(); Image(systemName: "checkmark").fontWeight(.semibold).foregroundStyle(Color.switchOn).accessibilityHidden(true) }
        }
    }

    private var questions: Binding<Bool> {
        Binding { app.source.notifications.showsQuestions } set: { on in
            do { try Pushes.shared.showsQuestions(on, app) } catch {
                refused += 1
                app.report(on ? "The Lock Screen goes on without questions" : "The Lock Screen may still show questions", error)
            }
        }
    }

    private func look() async {
        await Pushes.shared.register()
        for m in app.source.machines where m.reach == .online { status[m.id] = try? await app.source.deliveries(on: m.id) }
    }

    @ViewBuilder private func delivery(_ m: MachineRow) -> some View {
        let (text, bad) = words(m)
        let row = size.stacks ? AnyLayout(VStackLayout(alignment: .leading, spacing: 8)) : AnyLayout(HStackLayout(spacing: 12))
        row {
            said(m, text, bad)
            test(m)
        }
    }

    private func said(_ m: MachineRow, _ text: String, _ bad: Bool) -> some View {
        VStack(alignment: .leading, spacing: 1) {
            Text(verbatim: m.name)
            Text(verbatim: text).font(.subheadline).foregroundStyle(bad ? Color.fault : .muted)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
    }

    private func test(_ m: MachineRow) -> some View {
        Button { Task { await test(m.id) } } label: { Text(testing.contains(m.id) ? "Sending" : "Send Test").fixedSize() }
            .buttonStyle(.small)
            .disabled(m.reach != .online || testing.contains(m.id) || status[m.id]?.notifies == false)
            .accessibilityLabel("Send a test from \(m.name)")
    }

    private func test(_ id: String) async {
        testing.insert(id)
        await app.trying("The test was not sent") { _ = try await app.source.testNotification(on: id) }
        status[id] = (try? await app.source.deliveries(on: id)) ?? status[id]
        testing.remove(id)
    }

    /// A machine knows whether Apple took a notification, and no more.
    private func words(_ m: MachineRow) -> (String, Bool) {
        guard m.reach == .online else { return ("Not connected", false) }
        guard let s = status[m.id] else { return ("Not known yet", false) }
        if !s.notifies {
            return switch s.notifies_not {
            case .noKey: ("It has no key for notifications in its config.", true)
            case .oldServer: ("Its devtools server is too old. Restart it there.", true)
            default: ("The devtools server is not running there.", true)
            }
        }
        guard let d = s.last else { return ("Nothing sent yet", false) }
        let at = Times.clock(Times.date(d.at), app.now)
        if d.state == .sent { return ("Accepted by Apple at \(at)", false) }
        if d.status == 403 { return ("Key rejected at \(at). Check the key file named in the config.", true) }
        if d.status == 0 { return ("Apple was not reached at \(at).", true) }
        return ("Refused at \(at)" + (d.reason.isEmpty ? "." : ": \(d.reason)."), true)
    }
}
