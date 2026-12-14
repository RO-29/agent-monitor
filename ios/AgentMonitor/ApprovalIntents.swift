import AppIntents
import WidgetKit

// Member of both the app and the widget targets (the widget lists it in its Sources phase by path).
// The widget only needs these types to compile; the system runs LiveActivityIntent in the app process.

/// The app sets these hooks at launch; they hold the network code, which the widget target does not carry.
enum AnswerHook {
    @MainActor static var run: ((String, Bool) async -> String)?
}

enum ResumeHook {
    @MainActor static var run: ((String) async -> String)?
}

enum StopHook {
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

/// Resume a stopped Cursor session from a widget or Live Activity button.
struct ResumeSessionIntent: LiveActivityIntent {
    static var title: LocalizedStringResource = "Resume stopped session"
    static var isDiscoverable: Bool = false

    @Parameter(title: "Session") var sessionID: String

    init() {}
    init(sessionID: String) {
        self.sessionID = sessionID
    }

    @MainActor func perform() async throws -> some IntentResult & ReturnsValue<String> {
        let msg = await ResumeHook.run?(sessionID) ?? "The app is not ready. Open Agent Monitor and try again."
        WidgetCenter.shared.reloadAllTimelines()
        return .result(value: msg)
    }
}

/// Stop an active driven or watched run from a widget or Live Activity button.
struct StopRunIntent: LiveActivityIntent {
    static var title: LocalizedStringResource = "Stop active run"
    static var isDiscoverable: Bool = false

    @Parameter(title: "Target") var targetID: String
    @Parameter(title: "Driven") var isDriven: Bool

    init() {}
    init(targetID: String, isDriven: Bool) {
        self.targetID = targetID
        self.isDriven = isDriven
    }

    @MainActor func perform() async throws -> some IntentResult & ReturnsValue<String> {
        let msg = await StopHook.run?(targetID, isDriven) ?? "The app is not ready. Open Agent Monitor and try again."
        WidgetCenter.shared.reloadAllTimelines()
        return .result(value: msg)
    }
}
