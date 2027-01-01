import CryptoKit
import Foundation

// The codes and the transcript of a pairing: internal/phone/phonewire/
// enroll.go; docs/mobile-protocol.md, section 4.

/// How long a pairing code can be used, in seconds.
public let pairingSeconds = 5 * 60

/// Why a text is no code. A code of a later version has another prefix and
/// is `notACode` too.
public enum CodeError: Error, Hashable, Sendable {
    /// Not a code of this kind, or cut short.
    case notACode
}

private enum Bound {
    static let version: UInt8 = 1
    static let addresses = 8, address = 255, user = 64, name = 64, code = 4 << 10
    static let key = 32, sshKey = 65, id = 16
}

/// What the QR code of `devtools pair` says.
public struct PairingCode: Hashable, Sendable {
    /// 16 bytes.
    public var pairing: Data
    public var expires: Date
    /// The machine's raw ed25519 host key.
    public var hostKey: Data
    /// The seed of the throwaway ed25519 key.
    public var throwaway: Data
    public var port: Int
    public var user: String
    public var machine: String
    /// In the order to try them.
    public var addresses: [String]

    /// Reads a scanned or pasted code, blanks and line breaks in it
    /// ignored. It does not look at the clock. Throws `CodeError`.
    public init(_ text: String) throws {
        var r = try CodeReader(text, prefix: "devtools-pair-1.")
        pairing = try r.bytes(Bound.id)
        expires = Date(timeIntervalSince1970: TimeInterval(try r.integer(4)))
        hostKey = try r.bytes(Bound.key)
        throwaway = try r.bytes(Bound.key)
        port = try r.integer(2)
        user = try r.string(Bound.user)
        machine = try r.string(Bound.name)
        addresses = try r.addresses()
        try r.end()
    }

    /// The public half of the throwaway key, for the transcript.
    public var throwawayPublic: Data {
        // Every 32 bytes are a seed.
        (try? Curve25519.Signing.PrivateKey(rawRepresentation: throwaway).publicKey.rawRepresentation) ?? Data()
    }
}

/// What the app shows for `devtools pair --key`.
public struct KeysCode: Hashable, Sendable {
    /// The public point of the P-256 key, uncompressed (X9.63), 65 bytes.
    public var sshKey: Data
    /// X25519, 32 bytes.
    public var pushKey: Data
    public var name: String

    public init(sshKey: Data, pushKey: Data, name: String) {
        self.sshKey = sshKey
        self.pushKey = pushKey
        self.name = deviceName(name)
    }

    public var text: String {
        var b = Data([Bound.version])
        b.append(sshKey)
        b.append(pushKey)
        b.append(UInt8(name.utf8.count))
        b.append(contentsOf: name.utf8)
        b.append(contentsOf: SHA256.hash(data: b).prefix(4))
        return "devtools-keys-1." + b.base64URL
    }
}

/// What `devtools pair --key` answers with: nothing in it is secret.
public struct MachineCode: Hashable, Sendable {
    /// The device id the machine gave this phone, 32 hex digits.
    public var device: String
    public var hostKey: Data
    public var signKey: Data
    public var port: Int
    public var user: String
    public var machine: String
    public var addresses: [String]

    /// Throws `CodeError`.
    public init(_ text: String) throws {
        var r = try CodeReader(text, prefix: "devtools-machine-1.")
        device = try r.bytes(Bound.id).hex
        hostKey = try r.bytes(Bound.key)
        signKey = try r.bytes(Bound.key)
        port = try r.integer(2)
        user = try r.string(Bound.user)
        machine = try r.string(Bound.name)
        addresses = try r.addresses()
        try r.end()
    }

    public var paired: PairedMachine {
        PairedMachine(id: device, name: machine, user: user, port: port, addresses: addresses, hostKey: hostKey, signKey: signKey)
    }
}

/// A name the phone gives itself, made fit for a code: without control
/// characters and at most 64 bytes, "phone" when nothing is left.
public func deviceName(_ name: String) -> String {
    var out = ""
    for c in name {
        let plain = c.unicodeScalars.allSatisfy { $0.value >= 0x20 && !(0x7F...0x9F).contains($0.value) }
        guard plain else { continue }
        guard out.utf8.count + c.utf8.count <= Bound.name else { break }
        out.append(c)
    }
    return out.isEmpty ? "phone" : out
}

/// All an enrolment depends on (phonewire.Transcript). Both sides build it
/// from what they themselves sent, received and read from the code.
public struct EnrollTranscript: Hashable, Sendable {
    public let bytes: Data

    /// `throwaway` is the public half of the throwaway key, `hostKey` the
    /// key the machine showed, which was compared with the code, and `name`
    /// the `EnrollKeys.name` that was sent.
    public init(pairing: Data, hostKey: Data, throwaway: Data, sshKey: Data, pushKey: Data, signKey: Data, challenge: Data, name: String) {
        var b = Data()
        for part in [Data("devtools-enroll-1".utf8), pairing, hostKey, throwaway, sshKey, pushKey, signKey, challenge, Data(name.utf8)] {
            withUnsafeBytes(of: UInt32(part.count).bigEndian) { b.append(contentsOf: $0) }
            b.append(part)
        }
        bytes = b
    }

    /// The SHA-256 of `bytes`.
    public var hash: Data { Data(SHA256.hash(data: bytes)) }

    /// The three words both screens show: the first 33 bits of the hash.
    public var words: [String] {
        let n = hash.prefix(8).reduce(UInt64(0)) { $0 << 8 | UInt64($1) } >> 31
        return [n >> 22, n >> 11 & 2047, n & 2047].map { wordList[Int($0)] }
    }

    /// What the app signs with its ssh key (ECDSA P-256 with SHA-256).
    public var proofInput: Data { Data("devtools-enroll-proof-1\n".utf8) + hash }
}

/// Reads the bytes of a code. The first thing that does not fit throws.
private struct CodeReader {
    private var left: Data

    init(_ text: String, prefix: String) throws {
        let s = text.filter { !$0.isWhitespace }
        guard s.utf8.count <= Bound.code, s.hasPrefix(prefix),
            let b = Data(base64URL: String(s.dropFirst(prefix.count))), b.count >= 5
        else { throw CodeError.notACode }
        let body = b.dropLast(4)
        guard Data(SHA256.hash(data: body).prefix(4)) == Data(b.suffix(4)), body.first == Bound.version else {
            throw CodeError.notACode
        }
        left = body.dropFirst()
    }

    mutating func bytes(_ n: Int) throws -> Data {
        guard left.count >= n else { throw CodeError.notACode }
        defer { left = left.dropFirst(n) }
        return Data(left.prefix(n))
    }

    mutating func integer(_ n: Int) throws -> Int { try bytes(n).reduce(0) { $0 << 8 | Int($1) } }

    /// A string of 1 to `most` bytes without control characters.
    mutating func string(_ most: Int) throws -> String {
        let n = try integer(1)
        guard n > 0, n <= most, let s = String(data: try bytes(n), encoding: .utf8),
            s.unicodeScalars.allSatisfy({ $0.value >= 0x20 && !(0x7F...0x9F).contains($0.value) })
        else { throw CodeError.notACode }
        return s
    }

    mutating func addresses() throws -> [String] {
        let n = try integer(1)
        guard (1...Bound.addresses).contains(n) else { throw CodeError.notACode }
        return try (0..<n).map { _ in try string(Bound.address) }
    }

    func end() throws { guard left.isEmpty else { throw CodeError.notACode } }
}

extension Data {
    var base64URL: String {
        base64EncodedString().replacingOccurrences(of: "+", with: "-").replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }

    /// Strict: no padding, no other character, and no bits left over.
    init?(base64URL s: String) {
        guard s.utf8.allSatisfy({ ($0 | 0x20) >= 0x61 && ($0 | 0x20) <= 0x7A || (0x30...0x39).contains($0) || $0 == 0x2D || $0 == 0x5F }) else { return nil }
        let plain = s.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        guard let d = Data(base64Encoded: plain + String(repeating: "=", count: (4 - plain.utf8.count % 4) % 4)), d.base64URL == s else { return nil }
        self = d
    }
}
