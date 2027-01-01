import Store
import SwiftUI
import Transcript
import Wire

/// The machines, each with its reason when it does not answer, and the
/// settings of this device.
struct MachinesScreen: View {
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        let all = app.source.machines, there = all.filter(\.isThere), gone = all.filter { !$0.isThere }
        List {
            if !there.isEmpty {
                Section {
                    ForEach(there) { m in
                        Go { nav.go(.machine(m.id)) } label: { CellRow(symbol: machineSymbol(m.info?.os ?? "", m.name), title: m.name, detail: app.busy(m), trailing: m.reach == .connecting ? "Connecting" : "") }
                    }
                }
            }
            if !gone.isEmpty {
                Section {
                    ForEach(gone) { m in GoneMachine(machine: m) }
                } header: { Head("Not connected") } footer: { Foot("What you see of \(gone.count == 1 ? "it" : gone.count == 2 ? "these two" : "these") is what \(gone.count == 1 ? "it" : "they") last reported.") }
            }
            Section {
                Go { nav.go(.device) } label: { CellRow(symbol: thisDevice == "iPad" ? "ipad" : "iphone", title: "This \(thisDevice)", detail: "Notifications and key") }
            } header: { Head("This device") }
        }
        .grouped()
        .navigationTitle("Machines")
        .toolbarTitleDisplayMode(.large)
        .toolbar { ToolbarItem(placement: .primaryAction) { Button("Connect a Machine", systemImage: "plus") { nav.sheet = .pair } } }
    }
}

extension MachineRow {
    /// Its agents and terminals are heard now, or about to be.
    var isThere: Bool {
        switch reach {
        case .online: server != nil
        case .connecting: true
        default: false
        }
    }
}

extension AppModel {
    /// "1 needs you, 1 working".
    func busy(_ m: MachineRow) -> String {
        let rows = source.agents.filter { $0.machine == m.id && $0.parent.isEmpty && !$0.stale }
        func n(_ s: RowStatus) -> Int { rows.filter { $0.status == s }.count }
        let parts = [
            n(.needsYou) == 0 ? nil : n(.needsYou) == 1 ? "1 needs you" : "\(n(.needsYou)) need you", n(.failed) == 0 ? nil : "\(n(.failed)) failed",
            n(.working) == 0 ? nil : "\(n(.working)) working",
        ].compactMap(\.self)
        return parts.isEmpty ? "Nothing runs" : parts.joined(separator: ", ")
    }

    /// Why a machine is not there, and what to do.
    func reason(_ m: MachineRow) -> String {
        let seen = m.seen.map { " Last seen \(Self.last($0, now))." } ?? ""
        return switch m.reach {
        case .notReachable(let since): "Not reachable \(Times.since(since, now)). If it is asleep, wake it there."
        case .needsYou(let e): Say.link(e)
        default: "The devtools server is not running there." + seen
        }
    }

    private static func last(_ d: Date, _ now: Date) -> String {
        Calendar.current.isDate(d, inSameDayAs: now) ? "at \(Times.clock(d, now))" : "on " + Times.since(d, now).dropFirst("since ".count)
    }
}

private struct GoneMachine: View {
    var machine: MachineRow
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav

    var body: some View {
        HStack(spacing: 12) {
            // An arrow where nothing else stands at the end of the row.
            Go(leads: machine.act == nil) { nav.go(.machine(machine.id)) } label: {
                CellRow(symbol: machineSymbol(machine.info?.os ?? "", machine.name), title: machine.name, detail: app.reason(machine))
            }
            .buttonStyle(.plain).hoverEffect(.highlight)
            WayBack(machine: machine).buttonStyle(.small)
        }
    }
}

/// The button for what can be done here about a machine that is not there.
private struct WayBack: View {
    var machine: MachineRow
    @Environment(AppModel.self) private var app
    @Environment(Navigator.self) private var nav
    @State private var busy = false

    var body: some View {
        switch machine.act {
        case .pair?: Button("Pair") { nav.sheet = .pair }.accessibilityLabel("Pair \(machine.name) again")
        case .retry?: Button("Retry") { busy = true; Task { await app.source.redial(machine.id); busy = false } }.disabled(busy).accessibilityLabel("Try \(machine.name) again")
        case nil: EmptyView()
        }
    }
}

extension MachineRow {
    fileprivate enum Act { case pair, retry }
    /// One that sleeps is dialled again by itself.
    fileprivate var act: Act? {
        switch reach {
        case .notReachable: nil
        case .needsYou(let e): e.pairs ? .pair : nil
        default: isThere ? nil : .retry
        }
    }
}

extension LinkError {
    /// Pairing again is the way out.
    var pairs: Bool {
        switch self {
        case .loginRefused, .keyLost, .hostKeyChanged: true
        case .phone(let code, _): code == "revoked" || code == "unknown-device"
        default: false
        }
    }
}

/// One machine: what it is, what it can do, and how to let go of it.
struct MachineScreen: View {
    var id: String
    @Environment(AppModel.self) private var app
    @Environment(\.dismiss) private var dismiss
    @State private var harnesses: [HarnessInfo]?
    @State private var asked = false

    var body: some View {
        let m = app.machine(id), here = app.source.projects.filter { $0.machine == id }
        List {
            if let m {
                if !m.isThere { Section { Text(app.reason(m)).font(.subheadline); WayBack(machine: m) } } else { Section { Text(app.busy(m)) } }
                Section {
                    Fact("devtools", m.info.map { $0.version.isEmpty ? "Unknown" : $0.version } ?? "Unknown")
                    Fact("System", m.info.map { $0.os == "darwin" ? "macOS" : $0.os == "linux" ? "Linux" : $0.os } ?? "Unknown")
                    Fact("Projects", String(here.count))
                    if let seen = m.seen, !m.isThere { Fact("Last heard", Times.spoken(seen, app.now)) }
                }
                if m.isThere {
                    Section {
                        if let harnesses {
                            ForEach(harnesses, id: \.harness.rawValue) { h in
                                Fact(Words.harness(h.harness), !h.available ? "Not installed" : !h.logged_in ? "Not logged in" : h.version.isEmpty ? "Ready" : h.version)
                            }
                        } else {
                            ProgressView()
                        }
                    } header: { Head("Agents it can run") }
                }
                Section {
                    Button("Forget This Machine", role: .destructive) { asked = true }.foregroundStyle(Color.fault)
                } footer: {
                    Foot("Only this \(thisDevice) forgets it. To take its key away there, run devtools pair remove on \(m.name).")
                }
            } else {
                Text("This machine was forgotten.").quiet(.body)
            }
        }
        .grouped()
        .navigationTitle(m?.name ?? "Machine").toolbarTitleDisplayMode(.inline)
        .task(id: m?.isThere) { if m?.isThere == true { harnesses = (try? await app.source.harnesses(on: id)) ?? [] } }
        .confirmationDialog("Forget \(m?.name ?? "this machine")?", isPresented: $asked, titleVisibility: .visible) {
            Button("Forget", role: .destructive) { app.forget(id); dismiss() }
        } message: { Text("Its conversations and messages that were not sent leave this \(thisDevice).") }
    }
}
