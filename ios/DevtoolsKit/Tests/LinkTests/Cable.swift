#if os(macOS)
    import Darwin
    import Foundation

    /// The way between a phone and its machine, a port on 127.0.0.1 that
    /// leads to another: the tests lose what goes over it and cut it, at a
    /// moment they choose, or make it as slow as a mobile network.
    final class Cable: @unchecked Sendable {
        enum Way: Hashable { case toMachine, toPhone }

        let port: Int
        private let target: Int, listener: Int32
        private let lock = NSLock()
        private var open: Set<Int32> = []
        private var lost: Set<Way> = []
        private var down = false, over = false
        private var pace: Pace?

        /// A bad network, for each way of each connection. What TCP loses it
        /// sends again: whoever uses it sees a pause.
        struct Pace {
            var bytesPerSecond: Double = .infinity
            var delay: Double = 0
            /// How often a piece of at most 8 KiB is lost, and how long it
            /// takes until it comes all the same.
            var loss: Double = 0, pause: Double = 0.4
        }
        /// nil is as fast as it goes.
        func slow(_ pace: Pace?) { lock.withLock { self.pace = pace } }

        init(to target: Int) throws {
            self.target = target
            port = try Machine.freePort()
            listener = socket(AF_INET, SOCK_STREAM, 0)
            var on: Int32 = 1
            setsockopt(listener, SOL_SOCKET, SO_REUSEADDR, &on, socklen_t(MemoryLayout<Int32>.size))
            guard Machine.at(port, { bind(listener, $0, $1) }) == 0, listen(listener, 16) == 0 else { throw POSIXError(.EADDRINUSE) }
            Thread.detachNewThread { [self] in accepting() }
        }

        /// What goes this way from now on never arrives. Only `cut` may
        /// follow: what comes after a hole is no ssh any more.
        func lose(_ way: Way) { lock.withLock { _ = lost.insert(way) } }

        /// Ends every connection; new ones are refused until `mend`.
        func cut() {
            lock.withLock {
                down = true
                for fd in open { shutdown(fd, SHUT_RDWR) }
            }
        }
        func mend() {
            lock.withLock {
                lost = []
                down = false
            }
        }
        func end() {
            cut()
            lock.withLock { over = true }
            shutdown(listener, SHUT_RDWR)
            close(listener)
        }

        private func accepting() {
            while true {
                let phone = accept(listener, nil, nil)
                if lock.withLock({ over }) { return }
                guard phone >= 0 else {
                    usleep(10_000)
                    continue
                }
                let machine = socket(AF_INET, SOCK_STREAM, 0)
                guard !lock.withLock({ down }), Machine.at(target, { connect(machine, $0, $1) }) == 0 else {
                    close(phone)
                    close(machine)
                    continue
                }
                for fd in [phone, machine] {
                    var on: Int32 = 1
                    setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
                }
                lock.withLock {
                    open.formUnion([phone, machine])
                    // It was cut while it was dialled.
                    if down { for fd in [phone, machine] { shutdown(fd, SHUT_RDWR) } }
                }
                let both = DispatchGroup()
                for (from, to, way) in [(phone, machine, Way.toMachine), (machine, phone, .toPhone)] {
                    both.enter()
                    Thread.detachNewThread { [self] in
                        pump(from, to, way)
                        both.leave()
                    }
                }
                both.notify(queue: .global()) { [self] in
                    lock.withLock { open.subtract([phone, machine]) }
                    close(phone)
                    close(machine)
                }
            }
        }

        /// What was read and is on its way.
        private final class Line: @unchecked Sendable {
            let changed = NSCondition()
            var pieces: [(bytes: [UInt8], read: Double)] = [], held = 0
            var ended = false, broken = false
        }

        private func pump(_ from: Int32, _ to: Int32, _ way: Way) {
            let wire = Line(), done = DispatchSemaphore(value: 0)
            Thread.detachNewThread { [self] in
                deliver(wire, to, way)
                done.signal()
            }
            var buffer = [UInt8](repeating: 0, count: 8 << 10)
            while true {
                let n = read(from, &buffer, buffer.count)
                wire.changed.withLock {
                    if n > 0 {
                        wire.pieces.append((Array(buffer[..<n]), Self.now))
                        wire.held += n
                    } else {
                        wire.ended = true
                    }
                    wire.changed.broadcast()
                    // As much as a network holds; beyond it whoever sends
                    // has to wait.
                    while wire.held > 64 << 10, !wire.broken { wire.changed.wait() }
                }
                if n <= 0 || wire.changed.withLock({ wire.broken }) { break }
            }
            done.wait()
            shutdown(from, SHUT_RD)
            shutdown(to, SHUT_WR)
        }

        private static var now: Double { Double(DispatchTime.now().uptimeNanoseconds) / 1e9 }

        private func deliver(_ wire: Line, _ to: Int32, _ way: Way) {
            // The same losses in each run.
            var dice: UInt64 = way == .toPhone ? 7 : 11, free = 0.0
            while true {
                let next: (bytes: [UInt8], read: Double)? = wire.changed.withLock {
                    while wire.pieces.isEmpty, !wire.ended { wire.changed.wait() }
                    return wire.pieces.first
                }
                guard let next else { return }
                if let pace = lock.withLock({ down ? nil : pace }) {
                    dice = dice &* 6_364_136_223_846_793_005 &+ 1_442_695_040_888_963_407
                    let lost = Double(dice >> 33) / Double(1 << 31) < pace.loss
                    free = max(free, next.read) + Double(next.bytes.count) / pace.bytesPerSecond + (lost ? pace.pause : 0)
                    let wait = free + pace.delay - Self.now
                    if wait > 0 { usleep(UInt32(wait * 1e6)) }
                }
                var sent = lock.withLock { lost.contains(way) } ? next.bytes.count : 0
                while sent < next.bytes.count {
                    let w = next.bytes.withUnsafeBytes { write(to, $0.baseAddress! + sent, next.bytes.count - sent) }
                    if w <= 0 { break }
                    sent += w
                }
                wire.changed.withLock {
                    wire.pieces.removeFirst()
                    wire.held -= next.bytes.count
                    if sent < next.bytes.count { wire.broken = true }
                    wire.changed.broadcast()
                }
                if sent < next.bytes.count { return }
            }
        }
    }
#endif
