// The app's colours, for both appearances and with Increase Contrast. Primary
// text and backgrounds are the system's.
import SwiftUI

struct Theme {
    /// 0xRRGGBB.
    struct Palette: Equatable {
        var accent: Int
        /// On a button tinted with `accent`.
        var onAccent: Int
        var waiting: Int
        var failure: Int
        var secondary: Int
        /// Secondary text on the popover's glass, which a bright desktop lightens.
        var popoverSecondary: Int
    }

    static func palette(_ scheme: ColorScheme, _ contrast: ColorSchemeContrast) -> Palette {
        switch (scheme == .dark, contrast == .increased) {
        case (false, false):
            Palette(accent: 0x1F7A45, onAccent: 0xFFFFFF, waiting: 0x9A5B00, failure: 0xB3261E, secondary: 0x4E5753,
                popoverSecondary: 0x4E5753)
        case (false, true):
            Palette(accent: 0x125730, onAccent: 0xFFFFFF, waiting: 0x6B3F00, failure: 0x8A1610, secondary: 0x333A37,
                popoverSecondary: 0x333A37)
        case (true, false):
            Palette(accent: 0xA6E36E, onAccent: 0x10200A, waiting: 0xFFB454, failure: 0xFF8A7A, secondary: 0x9AA39E,
                popoverSecondary: 0xD2D8D4)
        case (true, true):
            Palette(accent: 0xC4F29B, onAccent: 0x000000, waiting: 0xFFCD8A, failure: 0xFFB5AA, secondary: 0xC5CCC8,
                popoverSecondary: 0xE8ECE9)
        }
    }

    let accent: Color
    let onAccent: Color
    let waiting: Color
    let failure: Color
    let secondary: Color
    let popoverSecondary: Color

    init(_ scheme: ColorScheme, _ contrast: ColorSchemeContrast) {
        let palette = Self.palette(scheme, contrast)
        accent = Color(hex: palette.accent)
        onAccent = Color(hex: palette.onAccent)
        waiting = Color(hex: palette.waiting)
        failure = Color(hex: palette.failure)
        secondary = Color(hex: palette.secondary)
        popoverSecondary = Color(hex: palette.popoverSecondary)
    }
}

/// The label of a button tinted with `accent`. The system drops the tint while the
/// button is disabled or its window is not the active one, and `onAccent` with it
/// its ground.
private struct OnAccent: ViewModifier {
    let enabled: Bool

    @Environment(\.appearsActive) private var isActive
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    func body(content: Content) -> some View {
        let theme = Theme(scheme, contrast)
        content.foregroundStyle(!enabled ? theme.secondary : isActive ? theme.onAccent : .primary)
    }
}

extension String {
    /// This name with a place for a line break after each underscore.
    var breakable: String { replacing("_", with: "_\u{200B}") }
}

extension View {
    func onAccent(enabled: Bool = true) -> some View {
        modifier(OnAccent(enabled: enabled))
    }
}

extension Color {
    fileprivate init(hex: Int) {
        self.init(
            .sRGB, red: Double(hex >> 16 & 0xFF) / 255, green: Double(hex >> 8 & 0xFF) / 255,
            blue: Double(hex & 0xFF) / 255)
    }
}
