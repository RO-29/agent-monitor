import SwiftUI
import UIKit

/// The project's own favicon from the Mac (PNG or ICO), else a two-letter monogram tinted by its name.
struct ProjectGlyph: View {
    let name: String
    var cwd: String?
    var size: CGFloat = 14
    @State private var image: UIImage?

    private static let hues: [Double] = [0, 20, 35, 48, 60, 85, 130, 155, 172, 188, 200, 215, 232, 255, 275, 295, 320, 342]
    @MainActor private static var cache: [String: UIImage?] = [:]

    static func hue(_ name: String) -> Double {
        var i = 0
        for u in name.lowercased().unicodeScalars { i = (i * 31 + Int(u.value)) % hues.count }
        return hues[i] / 360
    }

    static func monogram(_ name: String) -> String {
        let words = name.precomposedStringWithCompatibilityMapping
            .split(whereSeparator: { " ._/-".contains($0) }).map(String.init)
        guard let w = words.first, let first = w.first else { return "?" }
        let rest = w.dropFirst()
        let second = rest.first(where: \.isNumber) ?? (words.count > 1 ? words.last?.first : rest.last)
        return (String(first) + (second.map { String($0) } ?? "")).uppercased()
    }

    var body: some View {
        let h = Self.hue(name)
        Group {
            if let image {
                Image(uiImage: image).resizable().scaledToFit()
            } else {
                Text(Self.monogram(name.isEmpty ? "no project" : name))
                    .font(.system(size: size * 0.5, weight: .bold, design: .monospaced))
                    .minimumScaleFactor(0.6)
                    .foregroundStyle(Color(hue: h, saturation: 0.6, brightness: 0.85))
                    .frame(width: size, height: size)
                    .background(Color(hue: h, saturation: 0.7, brightness: 0.8).opacity(0.18))
            }
        }
        .frame(width: size, height: size)
        .clipShape(RoundedRectangle(cornerRadius: size * 0.25))
        .accessibilityHidden(true)
        .task(id: cwd) { await load() }
    }

    @MainActor private func load() async {
        guard let cwd, !cwd.isEmpty else { return }
        if let hit = Self.cache[cwd] { image = hit; return }
        let api = APIClient.shared
        guard let u = try? api.url("/api/project/icon?cwd=\(cwd.addingPercentEncoding(withAllowedCharacters: .alphanumerics) ?? cwd)") else { return }
        var req = URLRequest(url: u)
        api.authorize(&req)
        let got = try? await api.session.data(for: req)
        // SVG has no UIImage decoder, so it keeps the monogram.
        let img = got.flatMap { (data, resp) in (resp as? HTTPURLResponse)?.statusCode == 200 ? UIImage(data: data) : nil }
        Self.cache[cwd] = img
        image = img
    }
}
