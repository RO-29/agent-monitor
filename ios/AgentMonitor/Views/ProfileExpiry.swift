import SwiftUI

/// The expiry date of the provisioning profile inside this app; nil for App Store and simulator builds.
enum ProfileExpiry {
    static let date: Date? = {
        guard let url = Bundle.main.url(forResource: "embedded", withExtension: "mobileprovision"),
              let data = try? Data(contentsOf: url),
              let start = data.range(of: Data("<?xml".utf8)),
              let end = data.range(of: Data("</plist>".utf8), in: start.lowerBound..<data.endIndex),
              let plist = try? PropertyListSerialization.propertyList(from: data[start.lowerBound..<end.upperBound], format: nil) as? [String: Any]
        else { return nil }
        return plist["ExpirationDate"] as? Date
    }()
}

/// Warns 2 days before the profile expires: after that iOS does not open the app until the Mac signs it again.
struct ProfileExpiryBanner: View {
    var body: some View {
        if let d = ProfileExpiry.date, d.timeIntervalSinceNow < 2 * 86_400 {
            let gone = d.timeIntervalSinceNow <= 0
            Section {
                VStack(alignment: .leading, spacing: 4) {
                    Label(gone ? "The app profile expired" : "The app profile expires \(d.formatted(.relative(presentation: .named)))",
                          systemImage: "exclamationmark.triangle")
                        .font(.subheadline.weight(.semibold)).foregroundStyle(Tok.need)
                    Text("Keep the iPhone unlocked and on the same Wi-Fi as the build Mac. Its re-sign job then installs a new copy.")
                        .font(.caption).foregroundStyle(Tok.muted)
                }
                .padding(.vertical, 4)
                .listRowSeparator(.hidden)
            }
            .listRowBackground(Tok.bg)
            .accessibilityElement(children: .combine)
        }
    }
}
