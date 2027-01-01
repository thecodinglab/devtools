import CryptoKit
import Foundation
import Wire

/// A pairing as docs/mobile-protocol.md, section 4, has it: one per object.
/// A second `begin` ends the first.
public actor SSHPairing: Pairing {
    private let keys: any KeyProvider
    private nonisolated let sshKey: Data, pushKey: Data
    private let version: String
    private var connection: SSHConnection?
    private var channel: PhoneChannel?
    /// What `finish` makes the machine of, but for its id.
    private var begun: (code: PairingCode, signKey: Data)?

    /// How long the machine may take to answer, the user not included.
    static let patience: Duration = .seconds(30)
    /// How often `finish` logs in with the phone's own key to find out how a
    /// pairing ended whose connection was lost, and how long it waits
    /// between.
    static let tries = 5, between: Duration = .seconds(2)

    /// `sshKey` and `pushKey` are the public halves, as
    /// `DeviceKeys.publicKeys` gives them; `keys` has to be unlocked for
    /// `begin`.
    public init(keys: any KeyProvider, sshKey: Data, pushKey: Data, appVersion: String) {
        self.keys = keys
        self.sshKey = sshKey
        self.pushKey = pushKey
        version = appVersion
    }

    public func begin(code text: String, deviceName name: String) async throws -> [String] {
        await cancel()
        let code: PairingCode
        do {
            code = try PairingCode(text)
        } catch {
            throw LinkError.malformed("not a whole code of devtools pair")
        }
        guard code.expires > Date() else { throw LinkError.phone(code: "expired", text: "") }
        // Asked for before the machine is: a phone that cannot sign would
        // use the code up for nothing.
        let own = try await keys.loginKey()
        guard own.p256Public == sshKey else { throw LinkError.keyLost }
        guard let throwaway = try? Curve25519.Signing.PrivateKey(rawRepresentation: code.throwaway) else {
            throw LinkError.malformed("the code has no key")
        }
        do {
            let connection = try await dial(code, .ed25519(throwaway))
            self.connection = connection
            let channel = try await PhoneChannel.open("enroll", on: connection)
            self.channel = channel
            let name = Wire.deviceName(name)
            let answer = try await ask(
                EnrollKeys.with {
                    $0.ssh_key = sshKey
                    $0.push_key = pushKey
                    $0.name = name
                    $0.app = version
                }, id: 1, on: channel)
            guard answer.challenge.count == 32, answer.sign_key.count == 32 else { throw LinkError.malformed("a challenge of another length") }
            // The host key is the one the machine showed: the connection
            // would not be up with another than that of the code.
            let transcript = EnrollTranscript(
                pairing: code.pairing, hostKey: code.hostKey, throwaway: code.throwawayPublic, sshKey: sshKey, pushKey: pushKey,
                signKey: answer.sign_key, challenge: answer.challenge, name: name)
            let signature: Data
            do {
                signature = try own.sign(transcript.proofInput)
            } catch {
                throw LinkError.locked
            }
            _ = try await ask(EnrollProof.with { $0.signature = signature }, id: 2, on: channel)
            begun = (code, answer.sign_key)
            return transcript.words
        } catch {
            await cancel()
            throw error
        }
    }

    public func finish() async throws -> PairedMachine {
        guard let begun else { throw LinkError.notSent }
        // Asked again after `locked`: the connection is gone since then.
        guard let channel else { return try await find(begun.code, begun.signKey) }
        // The user has until the code expires, and a little for the clocks.
        let left = max(1, begun.code.expires.timeIntervalSinceNow + 30)
        let late = after(.seconds(left)) { channel.close() }
        defer { late.cancel() }
        do {
            let device = try await done(on: channel)
            await cancel()
            return machine(device, begun.code, begun.signKey)
        } catch LinkError.replyLost {
            // `cancel` closes the channel as well: then it is over.
            guard self.begun != nil, !Task.isCancelled else { throw LinkError.replyLost }
            return try await find(begun.code, begun.signKey)
        } catch {
            await cancel()
            throw error
        }
    }

    private func done(on channel: PhoneChannel) async throws -> String {
        while let message = try await channel.next() {
            switch message.type {
            case EnrollDone.type:
                let device = try message.decode(EnrollDone.self).device
                guard device.utf8.count == 32, Data(hex: device) != nil else { throw LinkError.malformed("a device without an id") }
                return device
            case EnrollRefused.type:
                let r = try message.decode(EnrollRefused.self)
                throw LinkError.refused(code: r.code, text: r.text)
            default: continue
            }
        }
        throw LinkError.replyLost
    }

    /// The connection was lost after the words. The machine may have let the
    /// phone in all the same: the phone's own key tells, and `info` gives
    /// the id. A login that is refused may be one that came too early.
    private func find(_ code: PairingCode, _ signKey: Data) async throws -> PairedMachine {
        await hangUp()
        var last = LinkError.replyLost
        for i in 0..<Self.tries {
            if i > 0 { try? await Task.sleep(for: Self.between) }
            // `cancel` may have come meanwhile.
            if Task.isCancelled || begun == nil { throw LinkError.replyLost }
            // Without Face ID nothing can be found out: that is no end.
            let key = try await keys.loginKey()
            do {
                let connection = try await dial(code, key)
                defer { connection.drop() }
                let channel = try await PhoneChannel.open("call " + Info.type, on: connection)
                let info = try await ask(Info(), id: 1, on: channel)
                guard !info.device.id.isEmpty else { throw LinkError.malformed("a device without an id") }
                begun = nil
                return machine(info.device.id, code, signKey)
            } catch let e as LinkError {
                last = e == .loginRefused ? .phone(code: "expired", text: "") : e
            }
        }
        begun = nil
        throw last
    }

    private func dial(_ code: PairingCode, _ key: LoginKey) async throws -> SSHConnection {
        do {
            return try await SSHConnection.dial(
                SSHTarget(user: code.user, port: code.port, addresses: code.addresses, hostKey: code.hostKey), key: key)
        } catch {
            throw error.error
        }
    }

    private func ask<R: WireRequest>(_ request: R, id: UInt64, on channel: PhoneChannel) async throws -> R.Reply {
        let late = after(Self.patience) { channel.close() }
        defer { late.cancel() }
        try await channel.exec.write(encode(request, id: id))
        guard let message = try await channel.next() else { throw LinkError.replyLost }
        // The pairing may end before the request is answered.
        if message.type == EnrollRefused.type {
            let r = try message.decode(EnrollRefused.self)
            throw LinkError.refused(code: r.code, text: r.text)
        }
        guard message.id == id else { throw LinkError.malformed("a reply to another request") }
        return try message.reply()
    }

    private nonisolated func machine(_ device: String, _ code: PairingCode, _ signKey: Data) -> PairedMachine {
        PairedMachine(
            id: device, name: code.machine, user: code.user, port: code.port, addresses: code.addresses, hostKey: code.hostKey, signKey: signKey)
    }

    public func keysCode(deviceName name: String) async throws -> String {
        KeysCode(sshKey: sshKey, pushKey: pushKey, name: name).text
    }

    public nonisolated func manual(machineCode text: String) throws -> PairedMachine {
        do {
            return try MachineCode(text).paired
        } catch {
            throw LinkError.malformed("not a whole code of devtools pair --key")
        }
    }

    /// Ends the pairing. On the machine that is a no.
    public func cancel() async {
        begun = nil
        await hangUp()
    }

    private func hangUp() async {
        channel?.close()
        channel = nil
        await connection?.close()
        connection = nil
    }
}
