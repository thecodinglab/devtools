import CryptoKit
import Foundation
import Wire

/// The phone's ssh key: in the Secure Enclave, usable only after Face ID, or
/// the throwaway key of a pairing.
///
/// A key in memory exists in the simulator and on a Mac alone, where the
/// tests need one. A build for a device does not have the case, so no
/// mistake there can log in with a key that needs no Face ID.
public enum LoginKey: Sendable {
    case enclave(SecureEnclave.P256.Signing.PrivateKey)
    case ed25519(Curve25519.Signing.PrivateKey)
    #if targetEnvironment(simulator) || os(macOS)
        case p256(P256.Signing.PrivateKey)
    #endif

    /// The public point of a P-256 key as it crosses the wire: X9.63,
    /// uncompressed, 65 bytes. nil for a throwaway key.
    public var p256Public: Data? {
        switch self {
        case .enclave(let k): k.publicKey.x963Representation
        case .ed25519: nil
        #if targetEnvironment(simulator) || os(macOS)
            case .p256(let k): k.publicKey.x963Representation
        #endif
        }
    }

    /// ECDSA with SHA-256, r and s of 32 bytes each. The Secure Enclave
    /// needs Face ID for it, which the key's LAContext may have already.
    func sign(_ data: Data) throws -> Data {
        switch self {
        case .enclave(let k): try k.signature(for: data).rawRepresentation
        case .ed25519(let k): try k.signature(for: data)
        #if targetEnvironment(simulator) || os(macOS)
            case .p256(let k): try k.signature(for: data).rawRepresentation
        #endif
        }
    }
}

/// Gives Link the key for a login. `DeviceKeys` is the app's: it holds the
/// LAContext of the last Face ID and throws `LinkError.locked` once the app
/// has been locked, and `LinkError.keyLost` when the Secure Enclave no
/// longer takes the key. Link asks for it for each login and keeps it no
/// longer than that login.
public protocol KeyProvider: Sendable {
    func loginKey() async throws -> LoginKey
}
