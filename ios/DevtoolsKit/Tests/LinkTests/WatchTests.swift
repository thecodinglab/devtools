#if os(macOS)
    import Foundation
    import Testing

    @testable import Link
    @testable import Wire

    /// Whatever ends the view of a pane, the machine is told to show nothing
    /// more: a pane that was fitted has the desk's size again.
    @Suite(.serialized) struct Watches {
        @Test func aPaneThatHasGoneLetsGoOfTheOneBefore() async throws {
            try await withLink { machine, link in
                try await link.online()
                let first = try await link.watch(session: "s1", pane: "p1")
                try await first.fit(cols: 60, rows: 30)
                #expect(await linkError { try await link.watch(session: "s1", pane: "p9") } == .refused(code: "no-pane", text: "no pane p9"))
                #expect(await eventually { machine.done("view.clear").count == 1 }, "the desk keeps the size of the phone")
                // The app has forgotten the first by then: it says nothing.
                await first.close()
                // And another can be watched, which nothing ends.
                let next = try await link.watch(session: "s1", pane: "p2")
                try await next.send(.scroll(top: 1))
                #expect(await eventually { machine.done("pane.scroll").count == 1 })
                #expect(machine.done("view.clear").count == 1 && machine.done.lastIndex(of: "view.clear {}")! < machine.done.firstIndex { $0.hasPrefix("view.set p2") }!)
                await next.close()
                #expect(await eventually { machine.done("view.clear").count == 2 })
            }
        }

        /// The view before a size that was refused is still there.
        @Test func aSizeThatIsRefusedLetsGoOfTheLast() async throws {
            try await withLink { machine, link in
                try await link.online()
                let watch = try await link.watch(session: "s1", pane: "p1")
                try await watch.fit(cols: 60, rows: 30)
                #expect(await linkError { try await watch.fit(cols: 999, rows: 30) } == .refused(code: "invalid", text: "no such size"))
                #expect(await eventually { machine.done("view.clear").count == 1 }, "the desk keeps the size of the phone")
                await watch.close()
                try await Task.sleep(for: .milliseconds(100))
                #expect(machine.done("view.clear").count == 1)
            }
        }
    }
#endif
