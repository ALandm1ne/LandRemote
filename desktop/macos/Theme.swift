import AppKit
import SwiftUI

enum Appearance: String, CaseIterable {
    case system, light, dark

    var title: String {
        switch self {
        case .system: return "跟随系统"
        case .light: return "浅色"
        case .dark: return "深色"
        }
    }

    var scheme: ColorScheme? {
        switch self {
        case .system: return nil
        case .light: return .light
        case .dark: return .dark
        }
    }

    var appKit: NSAppearance? {
        switch self {
        case .system: return nil
        case .light: return NSAppearance(named: .aqua)
        case .dark: return NSAppearance(named: .darkAqua)
        }
    }
}

enum Theme {
    private static func rgb(_ value: UInt32) -> NSColor {
        NSColor(
            srgbRed: CGFloat((value >> 16) & 255) / 255,
            green: CGFloat((value >> 8) & 255) / 255,
            blue: CGFloat(value & 255) / 255, alpha: 1)
    }

    private static func adaptive(_ light: UInt32, _ dark: UInt32) -> Color {
        Color(nsColor: NSColor(name: nil) { appearance in
            rgb(appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? dark : light)
        })
    }

    static let primary = adaptive(0x0038C2, 0x3465E8)
    static let primaryPressed = adaptive(0x002585, 0x2954CC)
    static let accentText = adaptive(0x0038C2, 0x8AB0FF)
    static let canvas = adaptive(0xF5F5F7, 0x121315)
    static let sidebar = canvas
    static let surface = adaptive(0xFFFFFF, 0x1A1B1E)
    static let group = adaptive(0xF5F5F7, 0x222428)
    static let control = adaptive(0xFFFFFF, 0x2B2E34)
    static let hover = adaptive(0xEBECEF, 0x282B31)
    static let selected = adaptive(0xE4E6EC, 0x30343D)
    static let pressed = adaptive(0xDCDFE7, 0x383D47)
    static let line = adaptive(0x000000, 0xFFFFFF).opacity(0.08)
    static let ink = adaptive(0x1D1D1F, 0xF5F5F7)
    static let secondary = adaptive(0x6E6E73, 0x9A9FA8)
    static let online = adaptive(0x14804A, 0x46C987)
    static let warning = adaptive(0x82490B, 0xF5CD8C)
    static let danger = adaptive(0xC92A38, 0xFF7B84)
    static let midnight = rgb(0x14161A)
    static let glassBorder = NSColor.white.withAlphaComponent(0.12)

    static let smallRadius: CGFloat = 5
    static let radius: CGFloat = 7
    static let cardRadius: CGFloat = 10
    static let largeRadius: CGFloat = 12
    static let caption = Font.system(size: 12)
    static let compact = Font.system(size: 13)
    static let body = Font.system(size: 14)
    static let title = Font.system(size: 17, weight: .semibold)
    static let heading = Font.system(size: 20, weight: .semibold)
    static let mono = Font.system(size: 12, design: .monospaced)
}

struct Hairline: View {
    @Environment(\.displayScale) private var scale

    var body: some View {
        Theme.line.frame(height: 1 / scale)
    }
}

struct InsetGroup<Content: View>: View {
    let title: String
    private let content: Content
    @Environment(\.displayScale) private var scale

    init(_ title: String, @ViewBuilder content: () -> Content) {
        self.title = title
        self.content = content()
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(title).font(Theme.body.weight(.semibold)).accessibilityAddTraits(.isHeader)
            VStack(alignment: .leading, spacing: 0) { content }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 14)
                .background(Theme.group, in: RoundedRectangle(cornerRadius: Theme.cardRadius))
                .overlay(RoundedRectangle(cornerRadius: Theme.cardRadius).strokeBorder(Theme.line, lineWidth: 1 / scale))
        }
    }
}

struct PreferenceRow<Content: View>: View {
    let title: String
    private let content: Content

    init(_ title: String, @ViewBuilder content: () -> Content) {
        self.title = title
        self.content = content()
    }

    var body: some View {
        HStack(spacing: 12) {
            Text(title).fixedSize()
            Spacer(minLength: 0)
            content
        }.frame(minHeight: 42)
    }
}

struct ActionStyle: ButtonStyle {
    var primary = false
    @Environment(\.isEnabled) private var enabled
    @Environment(\.displayScale) private var scale

    func makeBody(configuration: Configuration) -> some View {
        let fill = primary ? (configuration.isPressed ? Theme.primaryPressed : Theme.primary)
            : (configuration.isPressed ? Theme.pressed : Theme.control)
        let shape = RoundedRectangle(cornerRadius: Theme.radius)
        return configuration.label
            .font(Theme.compact.weight(.medium))
            .foregroundColor(primary ? .white : Theme.ink)
            .padding(.horizontal, 14)
            .frame(minHeight: 34)
            .background(fill, in: shape)
            .overlay(shape.strokeBorder(Theme.line, lineWidth: 1 / scale))
            .contentShape(shape)
            .opacity(enabled ? 1 : 0.48)
    }
}

struct SidebarStyle: ButtonStyle {
    let selected: Bool
    @State private var hovering = false

    func makeBody(configuration: Configuration) -> some View {
        let resting = selected ? Theme.selected : (hovering ? Theme.hover : Color.clear)
        return configuration.label
            .font(Theme.compact)
            .padding(.horizontal, 12)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(configuration.isPressed ? Theme.pressed : resting, in: RoundedRectangle(cornerRadius: Theme.radius))
            .overlay(alignment: .leading) {
                if selected {
                    Capsule().fill(Theme.primary).frame(width: 3, height: 20)
                }
            }
            .contentShape(Rectangle())
            .accessibilityAddTraits(selected ? .isSelected : [])
            .onHover { hovering = $0 }
    }
}
