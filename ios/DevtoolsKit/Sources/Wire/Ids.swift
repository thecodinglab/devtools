import Foundation

/// The id of a message the user sends (`ai.send` `client`): a version 7
/// UUID in lower case. Its first 48 bits are the unix milliseconds of `at`,
/// so that a host can tell an id it may have forgotten from a new one; the
/// rest is random.
public func clientID(at: Date) -> String {
    let ms = UInt64(max(0, at.timeIntervalSince1970 * 1000))
    var b = (0..<16).map { _ in UInt8.random(in: .min ... .max) }
    for i in 0..<6 { b[i] = UInt8(truncatingIfNeeded: ms >> (40 - 8 * i)) }
    b[6] = b[6] & 0x0F | 0x70
    b[8] = b[8] & 0x3F | 0x80
    return UUID(uuid: (b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15]))
        .uuidString.lowercased()
}

extension Data {
    /// The bytes of lower or upper case hexadecimal digits, nil for
    /// anything else.
    public init?(hex: String) {
        let digits = Array(hex.utf8)
        guard digits.count.isMultiple(of: 2) else { return nil }
        func value(_ c: UInt8) -> UInt8? {
            switch c {
            case 0x30...0x39: c - 0x30
            case 0x41...0x46: c - 0x41 + 10
            case 0x61...0x66: c - 0x61 + 10
            default: nil
            }
        }
        var out = Data(capacity: digits.count / 2)
        for i in stride(from: 0, to: digits.count, by: 2) {
            guard let high = value(digits[i]), let low = value(digits[i + 1]) else { return nil }
            out.append(high << 4 | low)
        }
        self = out
    }

    /// The bytes as lower case hexadecimal digits.
    public var hex: String {
        let digits = Array("0123456789abcdef".utf8)
        var out: [UInt8] = []
        out.reserveCapacity(count * 2)
        for b in self {
            out.append(digits[Int(b >> 4)])
            out.append(digits[Int(b & 15)])
        }
        return String(decoding: out, as: UTF8.self)
    }
}
