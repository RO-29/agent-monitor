import SwiftUI
import UIKit

// Warm Calm Reader light/dark tokens aligned with web/src/v3/styles/v3.css.
enum Tok {
    static let canvas = Color(light: 0xfbfaf7, dark: 0x1a1917)
    static let bg = Color(light: 0xf1eee8, dark: 0x141311)
    static let panel = Color(light: 0xffffff, dark: 0x22201d)
    static let panel2 = Color(light: 0xf5f2ec, dark: 0x1e1c1a)
    static let panel3 = Color(light: 0xebe6dd, dark: 0x2a2723)
    static let chipHover = Color(light: 0x24211d, dark: 0xece8e1, la: 0.05, da: 0.06)
    static let chipActive = Color(light: 0x24211d, dark: 0xece8e1, la: 0.09, da: 0.09)
    static let panelFloat = Color(light: 0xffffff, dark: 0x22201d)
    static let bubbleUser = Color(light: 0xefebe3, dark: 0x2c2925)
    static let codeBg = Color(light: 0x24211d, dark: 0xece8e1, la: 0.06, da: 0.08)
    static let lineHair = Color(light: 0x24211d, dark: 0xece8e1, la: 0.06, da: 0.06)
    static let line = Color(light: 0x24211d, dark: 0xece8e1, la: 0.09, da: 0.09)
    static let line2 = Color(light: 0x24211d, dark: 0xece8e1, la: 0.16, da: 0.16)
    static let fg = Color(light: 0x24211d, dark: 0xece8e1)
    static let fg2 = Color(light: 0x4a453e, dark: 0xc9c3b9)
    static let muted = Color(light: 0x625c54, dark: 0xa6a096)
    static let accent = Color(light: 0x1f5fae, dark: 0x8ab4f0)
    static let accentSoft = Color(light: 0x1f5fae, dark: 0x8ab4f0, la: 0.09, da: 0.14)
    static let need = Color(light: 0x9a5600, dark: 0xf69f16)
    static let needSoft = Color(light: 0x9a5600, dark: 0xf69f16, la: 0.09, da: 0.13)
    static let run = Color(light: 0x0e7490, dark: 0x4cc3d8)
    static let runSoft = Color(light: 0x0e7490, dark: 0x4cc3d8, la: 0.09, da: 0.11)
    static let ok = Color(light: 0x00854a, dark: 0x41cb7e)
    static let okSoft = Color(light: 0x00854a, dark: 0x41cb7e, la: 0.09, da: 0.11)
    static let err = Color(light: 0xcd2834, dark: 0xff6161)
    static let errSoft = Color(light: 0xcd2834, dark: 0xff6161, la: 0.08, da: 0.11)
    static let claude = Color(light: 0xb3552f, dark: 0xe08562)
    static let codex = Color(light: 0x1f7f68, dark: 0x4cbf9c)
    static let sub = Color(light: 0x7a58c4, dark: 0xa88cf0)
    static let subSoft = Color(light: 0x7a58c4, dark: 0xa88cf0, la: 0.08, da: 0.10)
    static let opencode = Color(light: 0xb3447a, dark: 0xe57aa8)
    static let gemini = Color(light: 0x5d7f1c, dark: 0xa9cc5c)
    static let cursor = Color(light: 0x525252, dark: 0xb9bfca)
    static let pi = Color(light: 0x946800, dark: 0xdeb853)
    static let idle = Color(light: 0xbdbdbd, dark: 0x464646)
    static let read = Color(light: 0x0b6dd3, dark: 0x71aeff)
    static let onOk = Color(light: 0xffffff, dark: 0x0d2316)
    /// Text and icons on the accent or a coloured tile.
    static let onAccent = Color(light: 0xffffff, dark: 0x141414)

    /// The agent colour token (--claude, --codex, ...); unknown agents use --muted.
    static func agent(_ a: String) -> Color {
        switch agentKey(a) {
        case "claude": return claude
        case "codex": return codex
        case "opencode": return opencode
        case "gemini": return gemini
        case "cursor": return cursor
        case "pi": return pi
        default: return muted
        }
    }
}

/// Chat reading density and typography mode, persisted via AppStorage.
enum ReaderMode: String, CaseIterable, Identifiable {
    case calm
    case technical
    case focus

    static let storageKey = "am.readerMode"
    static let prevStorageKey = "am.readerPrevMode"

    var id: String { rawValue }

    var label: String {
        switch self {
        case .calm: return "Calm"
        case .technical: return "Technical"
        case .focus: return "Focus"
        }
    }

    var icon: String {
        switch self {
        case .calm: return "text.book.closed"
        case .technical: return "terminal"
        case .focus: return "book.fill"
        }
    }
}

private struct ReaderModeKey: EnvironmentKey { static let defaultValue: ReaderMode = .calm }

extension EnvironmentValues {
    var readerMode: ReaderMode {
        get { self[ReaderModeKey.self] }
        set { self[ReaderModeKey.self] = newValue }
    }
}

// Type scale on iOS text styles so every size follows Dynamic Type; SF Pro for titles and text, SF Mono for code.
enum Typo {
    static func ui(_ size: CGFloat, _ w: Font.Weight = .regular) -> Font { .system(style(size), weight: w) }
    static func mono(_ size: CGFloat, _ w: Font.Weight = .regular) -> Font { .system(style(size), design: .monospaced, weight: w) }
    static func serif(_ size: CGFloat, _ w: Font.Weight = .semibold) -> Font { .system(style(size), weight: w) } // sans since the refine; the name stays for callers

    // Compact-aware helpers keep iPad (.regular) unchanged while lifting iPhone (.compact) to HIG sizes.
    static func metric(_ sizeClass: UserInterfaceSizeClass?, compact: CGFloat, regular: CGFloat) -> CGFloat {
        sizeClass == .compact ? compact : regular
    }
    static func ui(_ sizeClass: UserInterfaceSizeClass?, compact: CGFloat, regular: CGFloat, _ w: Font.Weight = .regular) -> Font {
        ui(metric(sizeClass, compact: compact, regular: regular), w)
    }
    static func mono(_ sizeClass: UserInterfaceSizeClass?, compact: CGFloat, regular: CGFloat, _ w: Font.Weight = .regular) -> Font {
        mono(metric(sizeClass, compact: compact, regular: regular), w)
    }
    static let xs = ui(11)
    static let sm = ui(12)
    static let meta = ui(13)
    static let body = ui(15)
    static let prose = ui(15)
    static let h3 = serif(20)
    static let h2 = serif(28)

    /// Nearest iOS text style for a web pixel size.
    static func style(_ size: CGFloat) -> Font.TextStyle {
        switch size {
        case ..<11.5: return .caption2
        case ..<12.5: return .caption
        case ..<14: return .footnote
        case ..<15.5: return .subheadline
        case ..<16.5: return .callout
        case ..<19: return .body
        case ..<21: return .title3
        case ..<25: return .title2
        case ..<31: return .title
        default: return .largeTitle
        }
    }
}

extension Tok {
    static let r1: CGFloat = 8, r2: CGFloat = 12, r3: CGFloat = 16
    static let s1: CGFloat = 4, s2: CGFloat = 8, s3: CGFloat = 12, s4: CGFloat = 16
}

/// A fixed-size decorative icon that still scales with Dynamic Type.
private struct AmIcon: ViewModifier {
    @ScaledMetric private var size: CGFloat
    private let weight: Font.Weight
    init(_ size: CGFloat, _ weight: Font.Weight) { _size = ScaledMetric(wrappedValue: size); self.weight = weight }
    func body(content: Content) -> some View { content.font(.system(size: size, weight: weight)) }
}

extension View {
    func amIcon(_ size: CGFloat, _ weight: Font.Weight = .regular) -> some View { modifier(AmIcon(size, weight)) }
    /// Shared sheet chrome: drag indicator and app background.
    func amSheet() -> some View { presentationDragIndicator(.visible).presentationBackground(Tok.bg) }
    /// Form-sized sheet on iPad (iOS 18+); iPhone keeps the full-height sheet.
    @ViewBuilder func amFormSheet() -> some View {
        if #available(iOS 18.0, *) { amSheet().presentationSizing(.form) } else { amSheet() }
    }
}

enum Space {
    static let xs: CGFloat = 4, s: CGFloat = 6, m: CGFloat = 8, l: CGFloat = 12, xl: CGFloat = 16, xxl: CGFloat = 20
    static let gutter: CGFloat = 16
}

enum Radius {
    static let chip: CGFloat = 8, btn: CGFloat = 10, row: CGFloat = 10, box: CGFloat = 10
    static let card: CGFloat = 14, ask: CGFloat = 14, bubble: CGFloat = 14, composer: CGFloat = 16
}

/// Elevated card surface with neutral fill, hairline border, and light shadow.
struct GlassSurface: ViewModifier {
    var cornerRadius: CGFloat = Radius.card
    var border: Color = Tok.line2

    func body(content: Content) -> some View {
        let shape = RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
        content
            .background(Tok.panel, in: shape)
            .overlay(shape.strokeBorder(border, lineWidth: 0.75))
            .shadow(color: .black.opacity(0.05), radius: 8, x: 0, y: 3)
    }
}

extension View {
    func glassSurface(cornerRadius: CGFloat = Radius.card, border: Color = Tok.line2) -> some View {
        modifier(GlassSurface(cornerRadius: cornerRadius, border: border))
    }
}

extension Color {
    /// A light/dark pair resolved per trait collection, like the web's two token sets.
    init(light: UInt32, dark: UInt32, la: CGFloat = 1, da: CGFloat = 1) {
        self.init(uiColor: UIColor { t in
            t.userInterfaceStyle == .dark ? UIColor(hex: dark, alpha: da) : UIColor(hex: light, alpha: la)
        })
    }
}

extension UIColor {
    convenience init(hex: UInt32, alpha: CGFloat = 1) {
        self.init(red: CGFloat((hex >> 16) & 0xff) / 255, green: CGFloat((hex >> 8) & 0xff) / 255,
                  blue: CGFloat(hex & 0xff) / 255, alpha: alpha)
    }
}

/// Normalises "cursor-agent" or "claude:<uuid>" to an icon key, as AgentIcon.tsx does.
func agentKey(_ agent: String) -> String {
    let a = (agent.lowercased().split(separator: ":").first.map(String.init)) ?? ""
    for k in ["cursor", "claude", "codex", "opencode", "gemini"] where a.hasPrefix(k) { return k }
    if a == "pi" || a.hasPrefix("pi-") { return "pi" }
    return a
}

func agentName(_ agent: String) -> String {
    let raw = agent.lowercased().split(separator: ":").first.map(String.init) ?? ""
    if raw == "codex-desktop" { return "Codex Desktop" }
    if raw == "claude-desktop" { return "Claude Desktop" }
    switch agentKey(agent) {
    case "claude": return "Claude Code"
    case "codex": return "Codex"
    case "opencode": return "OpenCode"
    case "gemini": return "Gemini"
    case "cursor": return "Cursor"
    case "pi": return "Pi"
    case "": return "Agent"
    default: return agent.capitalized
    }
}

enum Theme {
    static func color(for state: AgentState) -> Color {
        switch state {
        case .running: return Tok.run
        case .awaitingPermission: return Tok.need
        case .awaitingInput, .idle: return Tok.ok
        case .completed: return Tok.muted
        case .abandoned, .unknown: return Tok.idle
        }
    }

    static func label(for state: AgentState) -> String {
        switch state {
        case .running: return "Working"
        case .awaitingPermission: return "Needs you"
        case .awaitingInput, .idle: return "Ready"
        case .completed, .abandoned: return "Done"
        case .unknown: return "Unknown"
        }
    }

    static func icon(for tool: String) -> String {
        switch agentKey(tool) {
        case "claude": return "sparkles"
        case "codex": return "chevron.left.forwardslash.chevron.right"
        case "opencode": return "curlybraces"
        case "cursor": return "cursorarrow.rays"
        case "pi": return "function"
        default: return "terminal"
        }
    }

    /// Nav bars: large SF Pro titles on the page colour, system blur once content scrolls under; tab bar stays system.
    static func applyAppearance() {
        let ui = { (c: Color) in UIColor(c) }
        let large = UIFontMetrics(forTextStyle: .largeTitle).scaledFont(for: .systemFont(ofSize: 34, weight: .bold))
        let inline = UIFontMetrics(forTextStyle: .headline).scaledFont(for: .systemFont(ofSize: 17, weight: .semibold))
        func style(_ a: UINavigationBarAppearance) {
            a.largeTitleTextAttributes = [.foregroundColor: ui(Tok.fg), .font: large]
            a.titleTextAttributes = [.foregroundColor: ui(Tok.fg), .font: inline]
        }
        let std = UINavigationBarAppearance()
        std.configureWithDefaultBackground()
        style(std)
        let edge = UINavigationBarAppearance()
        edge.configureWithTransparentBackground()
        style(edge)
        UINavigationBar.appearance().standardAppearance = std
        UINavigationBar.appearance().compactAppearance = std
        UINavigationBar.appearance().scrollEdgeAppearance = edge
    }
}

/// Compact relative time from a unix-millis timestamp.
func relativeTime(_ millis: Int64) -> String {
    guard millis > 0 else { return "-" }
    let secs = Int((Double(Date().timeIntervalSince1970) - Double(millis) / 1000.0))
    if secs < 5 { return "now" }
    if secs < 60 { return "\(secs)s" }
    let mins = secs / 60
    if mins < 60 { return "\(mins)m" }
    let hrs = mins / 60
    if hrs < 24 { return "\(hrs)h" }
    return "\(hrs / 24)d"
}

/// Human token count: 12345 -> "12.3k".
func compactCount(_ n: Int64) -> String {
    if n < 1000 { return "\(n)" }
    if n < 1_000_000 { return String(format: "%.1fk", Double(n) / 1000) }
    return String(format: "%.1fM", Double(n) / 1_000_000)
}

/// Duration in ms as "820ms", "4.2s", "3m 10s".
func fmtDuration(_ ms: Int64) -> String {
    if ms < 1000 { return "\(ms)ms" }
    let s = Double(ms) / 1000
    if s < 60 { return String(format: "%.1fs", s) }
    let m = Int(s) / 60
    return "\(m)m \(Int(s) % 60)s"
}
