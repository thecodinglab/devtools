import Foundation

/// A type that crosses the wire. Every member has a value of its own when
/// the sender left it out, so a message never fails to decode because an
/// older or newer peer sent less or more (docs/mobile-protocol.md, section
/// 1). `init()` is the message with every member left out.
public protocol Message: Codable, Hashable, Sendable {
    init()
}

extension Message {
    /// A message with the members `set` gives it.
    public static func with(_ set: (inout Self) -> Void) -> Self {
        var m = Self()
        set(&m)
        return m
    }
}

/// A type with the value a missing member has.
public protocol Blank {
    static var blank: Self { get }
}

extension String: Blank { public static var blank: String { "" } }
extension Bool: Blank { public static var blank: Bool { false } }
extension Int: Blank { public static var blank: Int { 0 } }
extension Int64: Blank { public static var blank: Int64 { 0 } }
extension UInt64: Blank { public static var blank: UInt64 { 0 } }
extension Data: Blank { public static var blank: Data { Data() } }
extension Array: Blank { public static var blank: [Element] { [] } }
extension Dictionary: Blank { public static var blank: [Key: Value] { [:] } }

/// A member that decodes to its blank value when it is missing or null, and
/// is left out when it has that value.
@propertyWrapper
public struct Field<Value: Blank & Codable & Hashable & Sendable>: Codable, Hashable, Sendable {
    public var wrappedValue: Value

    public init() { wrappedValue = .blank }
    public init(wrappedValue: Value) { self.wrappedValue = wrappedValue }

    public init(from decoder: any Decoder) throws {
        let c = try decoder.singleValueContainer()
        wrappedValue = c.decodeNil() ? .blank : try c.decode(Value.self)
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.singleValueContainer()
        try c.encode(wrappedValue)
    }
}

extension KeyedDecodingContainer {
    public func decode<V>(_ type: Field<V>.Type, forKey key: Key) throws -> Field<V> {
        try decodeIfPresent(type, forKey: key) ?? Field()
    }

    /// A member that is a message of its own and never missing here
    /// (`ConversationState.session`): left out or null, it is the message
    /// that says nothing.
    public func decode<M: Message>(_ type: M.Type, forKey key: Key) throws -> M {
        try decodeIfPresent(type, forKey: key) ?? M()
    }
}

extension KeyedEncodingContainer {
    public mutating func encode<V>(_ value: Field<V>, forKey key: Key) throws {
        if value.wrappedValue != .blank {
            try encodeIfPresent(value as Field<V>?, forKey: key)
        }
    }
}

/// A word of an open enumeration. A word this build does not know decodes
/// too and equals none of the constants: show it plainly.
public protocol Word: RawRepresentable, Codable, Hashable, Sendable, Blank, ExpressibleByStringLiteral
where RawValue == String {
    init(rawValue: String)
}

extension Word {
    public static var blank: Self { Self(rawValue: "") }
    public init(stringLiteral value: String) { self.init(rawValue: value) }
    public init(from decoder: any Decoder) throws {
        self.init(rawValue: try decoder.singleValueContainer().decode(String.self))
    }
    public func encode(to encoder: any Encoder) throws {
        var c = encoder.singleValueContainer()
        try c.encode(rawValue)
    }
}

/// Any JSON, for the content of a form.
public enum JSONValue: Codable, Hashable, Sendable {
    case null, bool(Bool), number(Double), string(String), array([JSONValue]), object([String: JSONValue])

    public init(from decoder: any Decoder) throws {
        let c = try decoder.singleValueContainer()
        if c.decodeNil() { self = .null }
        else if let v = try? c.decode(Bool.self) { self = .bool(v) }
        else if let v = try? c.decode(Double.self) { self = .number(v) }
        else if let v = try? c.decode(String.self) { self = .string(v) }
        else if let v = try? c.decode([JSONValue].self) { self = .array(v) }
        else { self = .object(try c.decode([String: JSONValue].self)) }
    }

    public func encode(to encoder: any Encoder) throws {
        var c = encoder.singleValueContainer()
        switch self {
        case .null: try c.encodeNil()
        case .bool(let v): try c.encode(v)
        case .number(let v): try c.encode(v)
        case .string(let v): try c.encode(v)
        case .array(let v): try c.encode(v)
        case .object(let v): try c.encode(v)
        }
    }
}

/// A request that is answered with `ok` or `err`. `Reply` is what the ok
/// holds beside `t` and `id`.
public protocol WireRequest: Message {
    associatedtype Reply: Message
    static var type: String { get }
}

/// The reply of a request whose ok says nothing.
public struct Done: Message { public init() {} }
