import Store
import SwiftUI
import UIKit

extension Photo {
    /// JPEG with at most 2000 points on its longer side, which is as much as
    /// an agent looks at, and without where and when it was taken.
    static func converted(_ data: Data) async -> Photo? {
        await Task.detached(priority: .userInitiated) {
            let options: [CFString: Any] = [
                kCGImageSourceCreateThumbnailFromImageAlways: true, kCGImageSourceCreateThumbnailWithTransform: true, kCGImageSourceThumbnailMaxPixelSize: 2000,
            ]
            guard let source = CGImageSourceCreateWithData(data as CFData, nil), let image = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary),
                let jpeg = UIImage(cgImage: image).jpegData(compressionQuality: 0.85)
            else { return nil }
            return Photo(name: "photo.jpg", data: jpeg)
        }.value
    }
}

/// The system's camera.
struct CameraView: UIViewControllerRepresentable {
    var taken: @MainActor (Data) -> Void
    @Environment(\.dismiss) private var dismiss

    func makeUIViewController(context: Context) -> UIImagePickerController {
        let c = UIImagePickerController()
        c.sourceType = UIImagePickerController.isSourceTypeAvailable(.camera) ? .camera : .photoLibrary
        c.delegate = context.coordinator
        return c
    }
    func updateUIViewController(_: UIImagePickerController, context: Context) {}
    func makeCoordinator() -> Coordinator { Coordinator(taken: taken) { dismiss() } }

    final class Coordinator: NSObject, UIImagePickerControllerDelegate, UINavigationControllerDelegate {
        let taken: @MainActor (Data) -> Void
        let done: @MainActor () -> Void
        init(taken: @escaping @MainActor (Data) -> Void, done: @escaping @MainActor () -> Void) {
            self.taken = taken
            self.done = done
        }
        func imagePickerController(_: UIImagePickerController, didFinishPickingMediaWithInfo info: [UIImagePickerController.InfoKey: Any]) {
            if let i = info[.originalImage] as? UIImage, let d = i.jpegData(compressionQuality: 0.95) { taken(d) }
            done()
        }
        func imagePickerControllerDidCancel(_: UIImagePickerController) { done() }
    }
}
