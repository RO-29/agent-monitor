import AppIntents
import WidgetKit

// Member of both the app and the widget targets (the widget lists it in its Sources phase by path).
// The widget only needs these types to compile; the system runs LiveActivityIntent in the app process.

/// The app sets this at launch; it holds the network code, which the widget target does not carry.
enum AnswerHook {
    @MainActor static var run: ((String, Bool) async -> String)?
}

/// Approve or deny one approval from a widget or Live Activity button.
struct AnswerApprovalIntent: LiveActivityIntent {
    static var title: LocalizedStringResource = "Answer approval"
    static var isDiscoverable: Bool = false

    @Parameter(title: "Approval") var approvalID: String
    @Parameter(title: "Allow") var allow: Bool

    init() {}
    init(approvalID: String, allow: Bool) {
        self.approvalID = approvalID
        self.allow = allow
    }

    @MainActor func perform() async throws -> some IntentResult & ReturnsValue<String> {
        let msg = await AnswerHook.run?(approvalID, allow) ?? "The app is not ready. Open Agent Monitor and try again."
        WidgetCenter.shared.reloadAllTimelines()
        return .result(value: msg)
    }
}
