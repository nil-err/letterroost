import CoreImage
import CoreImage.CIFilterBuiltins
import SwiftUI

#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

public extension View {
    @ViewBuilder
    func lrInlineNavigationTitle() -> some View {
        #if os(iOS)
        self.navigationBarTitleDisplayMode(.inline)
        #else
        self
        #endif
    }

    @ViewBuilder
    func lrNoAutocapitalization() -> some View {
        #if os(iOS)
        self.textInputAutocapitalization(.never)
        #else
        self
        #endif
    }

    @ViewBuilder
    func lrURLKeyboard() -> some View {
        #if os(iOS)
        self.keyboardType(.URL).textInputAutocapitalization(.never).autocorrectionDisabled()
        #else
        self.autocorrectionDisabled()
        #endif
    }

    @ViewBuilder
    func lrEmailKeyboard() -> some View {
        #if os(iOS)
        self.keyboardType(.emailAddress).textInputAutocapitalization(.never).autocorrectionDisabled()
        #else
        self.autocorrectionDisabled()
        #endif
    }

    @ViewBuilder
    func lrNumberKeyboard() -> some View {
        #if os(iOS)
        self.keyboardType(.numberPad)
        #else
        self
        #endif
    }

    /// Standard bordered input container adhering to WCAG 2.2 SC 1.4.11 (`borderStrong` >= 3:1).
    func lrInputChrome() -> some View {
        let shape = RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
        return self
            .padding(.horizontal, 12)
            .padding(.vertical, 10)
            .background(DesignTokens.bgSurface, in: shape)
            .overlay(shape.stroke(DesignTokens.borderStrong, lineWidth: 1))
    }

    /// Standard flat card chrome (`12pt` continuous radius + `1px borderSubtle`).
    func lrCardChrome() -> some View {
        let shape = RoundedRectangle(cornerRadius: DesignTokens.Radius.card, style: .continuous)
        return self
            .background(DesignTokens.bgSurface, in: shape)
            .overlay(shape.stroke(DesignTokens.borderSubtle, lineWidth: 1))
    }
}

public enum PlatformClipboard {
    @MainActor
    public static func copy(_ string: String) {
        #if os(iOS)
        UIPasteboard.general.string = string
        #elseif os(macOS)
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(string, forType: .string)
        #endif
    }
}

/// Offline local QR code generator (zero third-party image requests).
public enum LocalQRCodeRenderer {
    public static func swiftUIImage(for content: String, scale: CGFloat = 8) -> Image? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(content.utf8)
        filter.correctionLevel = "M"
        guard let output = filter.outputImage else { return nil }
        let transformed = output.transformed(by: CGAffineTransform(scaleX: scale, y: scale))
        let context = CIContext()
        guard let cgImage = context.createCGImage(transformed, from: transformed.extent) else { return nil }
        #if os(iOS)
        return Image(uiImage: UIImage(cgImage: cgImage))
        #elseif os(macOS)
        return Image(nsImage: NSImage(cgImage: cgImage, size: NSSize(width: transformed.extent.width, height: transformed.extent.height)))
        #endif
    }
}
