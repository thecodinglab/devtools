import CryptoKit
import Foundation

/// Why a push shows nothing but the sentence it came with.
public enum PushError: Error, Hashable, Sendable {
    /// Of a later version, not for this phone's key, or changed on the way.
    case sealed
    /// No machine this phone is paired with signed it for this phone.
    case signature
    /// Its text is not what this build reads, or names another event.
    case payload
    /// Shown before.
    case seen
    /// Older than an hour, or from the future.
    case time
}

/// Opens a push as the notification extension does (docs/mobile-protocol.md,
/// section 9): decrypts it, checks who signed it, and holds it against every
/// rule of phonewire.Payload.
public enum PushOpener {
    /// How many events that were shown are remembered.
    public static let maxSeen = 512
    static let maxAge: TimeInterval = 60 * 60, maxAhead: TimeInterval = 5 * 60
    private static let info = Data("devtools-push-1".utf8)

    /// The payload, when it may be shown. `seen` holds the events shown
    /// before (`PushPayload.event`); the caller adds this one. Throws
    /// `PushError`; the caller then leaves the notification as it is and
    /// keeps nothing.
    public static func open(_ push: SealedPush, key: Curve25519.KeyAgreement.PrivateKey, machines: [PairedMachine], now: Date, seen: Set<String>) throws -> PushPayload {
        guard push.v == phoneVersion else { throw PushError.sealed }
        let plain: Data
        do {
            var recipient = try HPKE.Recipient(privateKey: key, ciphersuite: .Curve25519_SHA256_ChachaPoly, info: info, encapsulatedKey: push.k)
            plain = try recipient.open(push.c, authenticating: Data(push.e.utf8))
        } catch {
            throw PushError.sealed
        }
        guard plain.count > 64 else { throw PushError.sealed }
        let signature = Data(plain.prefix(64)), json = Data(plain.dropFirst(64))
        guard let payload = try? JSONDecoder().decode(PushPayload.self, from: json) else { throw PushError.payload }
        // The payload names the device, which only one machine knows this
        // phone by; that machine's key has to have signed it.
        let signed = info + Data("\n".utf8) + json
        let known = machines.contains { m in
            m.id == payload.device && (try? Curve25519.Signing.PublicKey(rawRepresentation: m.signKey))?.isValidSignature(signature, for: signed) == true
        }
        guard known else { throw PushError.signature }
        guard payload.v == phoneVersion, !payload.event.isEmpty, payload.event == push.e else { throw PushError.payload }
        guard !seen.contains(payload.event) else { throw PushError.seen }
        let age = now.timeIntervalSince1970 - Double(payload.at) / 1000
        guard age <= maxAge, age >= -maxAhead else { throw PushError.time }
        return payload
    }
}
