@preconcurrency import AVFoundation
import SwiftUI

/// The camera, looking for the code of `devtools pair`. It gives each code
/// once.
struct Scanner: View {
    var found: @MainActor (String) -> Void
    /// The user has said no. The screen around it says so where there is
    /// room, and leads to Settings.
    @Binding var denied: Bool
    static let hasCamera = AVCaptureDevice.default(for: .video) != nil
    @Environment(\.dynamicTypeSize) private var size

    var body: some View {
        ZStack {
            Color(red: 0.13, green: 0.14, blue: 0.17)
            if Self.hasCamera, !denied { CameraFeed(found: found) }
            Corners().stroke(.white, style: StrokeStyle(lineWidth: 3, lineCap: .round, lineJoin: .round)).frame(width: 210, height: 210).padding(.top, 40).padding(.bottom, 32)
            if !Self.hasCamera || denied {
                VStack(spacing: 6) {
                    Image(systemName: "camera").font(.title2)
                    if !size.stacks { Text(denied ? "The camera is off for devtools." : "No camera here. Paste the code.").font(.subheadline).multilineTextAlignment(.center) }
                }
                .foregroundStyle(.white).frame(width: 170)
            }
        }
        .environment(\.colorScheme, .dark)
        .accessibilityElement(children: .combine)
        .accessibilityLabel(denied ? "The camera is off for devtools" : Self.hasCamera ? "Camera. Point it at the code." : "No camera")
        .task { if Self.hasCamera { denied = !(await AVCaptureDevice.requestAccess(for: .video)) } }
    }

    /// Four corners of a square.
    private struct Corners: Shape {
        func path(in r: CGRect) -> Path {
            var p = Path()
            let a: CGFloat = 26, c: CGFloat = 14
            for (x, y, dx, dy) in [(r.minX, r.minY, 1.0, 1.0), (r.maxX, r.minY, -1, 1), (r.maxX, r.maxY, -1, -1), (r.minX, r.maxY, 1, -1)] {
                p.move(to: CGPoint(x: x + dx * a, y: y))
                p.addLine(to: CGPoint(x: x + dx * c, y: y))
                p.addQuadCurve(to: CGPoint(x: x, y: y + dy * c), control: CGPoint(x: x, y: y))
                p.addLine(to: CGPoint(x: x, y: y + dy * a))
            }
            return p
        }
    }
}

private struct CameraFeed: UIViewRepresentable {
    var found: @MainActor (String) -> Void

    func makeUIView(context: Context) -> Feed { Feed(found) }
    func updateUIView(_ v: Feed, context: Context) { v.found = found }
    static func dismantleUIView(_ v: Feed, coordinator: ()) { v.stop() }

    final class Feed: UIView, AVCaptureMetadataOutputObjectsDelegate {
        var found: @MainActor (String) -> Void
        private var last = ""
        // Starting and stopping blocks, so it is done on a queue of its own.
        private nonisolated(unsafe) let session = AVCaptureSession()
        private let queue = DispatchQueue(label: "camera")
        override class var layerClass: AnyClass { AVCaptureVideoPreviewLayer.self }

        init(_ found: @escaping @MainActor (String) -> Void) {
            self.found = found
            super.init(frame: .zero)
            guard let device = AVCaptureDevice.default(for: .video), let input = try? AVCaptureDeviceInput(device: device), session.canAddInput(input) else { return }
            session.addInput(input)
            let output = AVCaptureMetadataOutput()
            guard session.canAddOutput(output) else { return }
            session.addOutput(output)
            output.setMetadataObjectsDelegate(self, queue: .main)
            output.metadataObjectTypes = [.qr]
            let layer = self.layer as? AVCaptureVideoPreviewLayer
            layer?.session = session
            layer?.videoGravity = .resizeAspectFill
            queue.async { [session] in session.startRunning() }
        }
        required init?(coder: NSCoder) { fatalError("not in a storyboard") }

        func stop() { queue.async { [session] in session.stopRunning() } }

        nonisolated func metadataOutput(_: AVCaptureMetadataOutput, didOutput objects: [AVMetadataObject], from _: AVCaptureConnection) {
            guard let text = objects.compactMap({ ($0 as? AVMetadataMachineReadableCodeObject)?.stringValue }).first else { return }
            MainActor.assumeIsolated {
                guard text != last else { return }
                last = text
                found(text)
            }
        }
    }
}
