import Foundation

// Framing (docs/mobile-protocol.md, section 1): four bytes of length,
// big-endian, and one JSON object of that length. The same on every channel.

/// The longest message either side sends or takes, in bytes (proto.MaxMessage).
public let maxMessage = 4 << 20

/// One message as it came: its type, its id where it has one, and its whole
/// JSON, from which `decode` reads the rest.
public struct Envelope: Sendable, Hashable {
    public var type: String
    public var id: UInt64?
    public var body: Data

    public init(type: String, id: UInt64?, body: Data) {
        self.type = type
        self.id = id
        self.body = body
    }

    /// Reads the envelope of one JSON object. Throws `LinkError.malformed`
    /// for anything that is none.
    init(_ body: Data) throws {
        struct Head: Decodable {
            let t: String
            let id: UInt64?
        }
        guard let head = try? JSONDecoder().decode(Head.self, from: body) else {
            throw LinkError.malformed("a message without a type")
        }
        self.init(type: head.t, id: head.id, body: body)
    }

    /// The message as `M`, whose members are beside `t` and `id`. Throws
    /// `LinkError.malformed` when a member has another type than `M` says.
    public func decode<M: Message>(_: M.Type = M.self) throws -> M {
        do {
            return try JSONDecoder().decode(M.self, from: body)
        } catch {
            throw LinkError.malformed("\(type) does not read as \(M.self)")
        }
    }

    /// What an `err` says, nil for any other message. Both texts are the
    /// machine's: foreign, and possibly empty.
    public var refusal: LinkError? {
        guard type == "err" else { return nil }
        let e = (try? decode(Refusal.self)) ?? Refusal()
        return .refused(code: e.code, text: e.text)
    }

    /// The reply to a request: the ok, or the error of the err.
    public func reply<M: Message>(_: M.Type = M.self) throws -> M {
        if let e = refusal { throw e }
        return try decode(M.self)
    }
}

struct Refusal: Message {
    @Field var code: String
    @Field var text: String
}

/// Puts the messages of a channel together from the pieces in which its
/// bytes arrive. It holds at most one message that is not whole and what
/// was added behind it.
public struct FrameDecoder: Sendable {
    private var buffer = Data()

    public init() {}

    /// Adds bytes and gives the messages that are whole now. Throws
    /// `LinkError.malformed` for a length of 0 or above `maxMessage`, and
    /// for a body that is no message: the channel is then of no more use.
    public mutating func add(_ data: Data) throws -> [Envelope] {
        append(data)
        var out: [Envelope] = []
        while let e = try next() { out.append(e) }
        return out
    }

    /// Adds bytes without reading them. With `next` and `rest` it serves a
    /// channel where bytes that are no message follow one (image.get).
    public mutating func append(_ data: Data) { buffer.append(data) }

    /// The next message, nil while it is not whole.
    public mutating func next() throws -> Envelope? {
        guard buffer.count >= 4 else { return nil }
        let length = buffer.prefix(4).reduce(0) { $0 << 8 | Int($1) }
        guard length > 0, length <= maxMessage else {
            throw LinkError.malformed("a message of \(length) bytes")
        }
        guard buffer.count >= 4 + length else { return nil }
        // Copies, so that neither keeps the memory of the other.
        let body = Data(buffer.dropFirst(4).prefix(length))
        buffer = Data(buffer.dropFirst(4 + length))
        return try Envelope(body)
    }

    /// What has been added and not read as a message yet; it is taken out.
    public mutating func rest() -> Data {
        defer { buffer = Data() }
        return buffer
    }

    /// Whether bytes of an unfinished message are held: a channel that ends
    /// then was cut.
    public var isPartial: Bool { !buffer.isEmpty }
}

/// A message and the envelope's members beside its own.
private struct Whole<M: Message>: Encodable {
    enum Key: String, CodingKey { case t, id }
    let type: String, id: UInt64?, message: M

    func encode(to encoder: any Encoder) throws {
        try message.encode(to: encoder)
        var c = encoder.container(keyedBy: Key.self)
        try c.encode(type, forKey: .t)
        try c.encodeIfPresent(id, forKey: .id)
    }
}

/// The message as it goes over a channel: framed, with `t` and, for a
/// request, `id` beside its members. Throws `LinkError.malformed` when it
/// is longer than a message may be.
public func encode<M: Message>(_ message: M, type: String, id: UInt64?) throws -> Data {
    let encoder = JSONEncoder()
    encoder.outputFormatting = .withoutEscapingSlashes
    let body: Data
    do {
        body = try encoder.encode(Whole(type: type, id: id, message: message))
    } catch {
        throw LinkError.malformed("\(type) cannot be written as JSON")
    }
    guard body.count <= maxMessage else {
        throw LinkError.malformed("\(type) is longer than a message may be")
    }
    var framed = withUnsafeBytes(of: UInt32(body.count).bigEndian) { Data($0) }
    framed.append(body)
    return framed
}

/// A request, framed.
public func encode<R: WireRequest>(_ request: R, id: UInt64) throws -> Data {
    try encode(request, type: R.type, id: id)
}
