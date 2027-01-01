import CryptoKit
import NIOSSH
import Testing

@testable import Link

// Holds that the pinned release of swift-nio-ssh takes each kind of key a
// LoginKey can be.
@Test func theLibraryTakesEveryKindOfKey() {
    let key = LoginKey.p256(P256.Signing.PrivateKey())
    switch key {
    case .enclave(let k): _ = NIOSSHPrivateKey(secureEnclaveP256Key: k)
    case .p256(let k): #expect(String(openSSHPublicKey: NIOSSHPrivateKey(p256Key: k).publicKey).hasPrefix("ecdsa-sha2-nistp256 "))
    case .ed25519(let k): _ = NIOSSHPrivateKey(ed25519Key: k)
    }
}
