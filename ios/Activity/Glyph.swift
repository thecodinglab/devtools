import SwiftUI
import Transcript

/// A mark of the app, in the colour of what stands around it.
struct Glyph: View {
    var mark: Mark
    var side: CGFloat = 22

    var body: some View {
        let s = mark.shape, scale = side / Mark.box
        let path = Path(s.path).applying(CGAffineTransform(scaleX: scale, y: scale))
        Group {
            if s.width > 0 {
                path.stroke(style: StrokeStyle(lineWidth: s.width * scale, lineCap: s.dash.isEmpty ? .round : .butt, lineJoin: .round, dash: s.dash.map { $0 * scale }))
            } else {
                path.fill()
            }
        }
        .frame(width: side, height: side)
        .accessibilityHidden(true)
    }
}
