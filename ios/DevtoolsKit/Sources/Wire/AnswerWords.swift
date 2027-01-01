/// How the answers a harness offers read, in the app and on the buttons of a
/// notification alike.
public enum AnswerWords {
    /// An answer without the mark a harness gives the one it suggests, and
    /// whether it had one.
    public static func option(_ label: String) -> (label: String, suggested: Bool) {
        for mark in [" (Recommended)", " (recommended)"] where label.hasSuffix(mark) { return (String(label.dropLast(mark.count)), true) }
        return (label, false)
    }

    /// A decision about an approval, which a harness sends as a code.
    public static func decision(_ code: String) -> String {
        switch code {
        case "allow", "accept": "Allow"
        case "acceptForSession", "allowForSession": "Allow for this session"
        case "deny", "decline", "denied": "Deny"
        case "cancel": "Cancel the turn"
        default: code
        }
    }
}
