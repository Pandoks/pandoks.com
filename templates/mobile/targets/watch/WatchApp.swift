import SwiftUI
import WatchConnectivity

@main
struct WatchApp: App {
  @State private var phoneSession = PhoneSession()

  var body: some Scene {
    WindowGroup {
      ScrollView {
        VStack(spacing: 12) {
          Text(phoneSession.valueFromPhone ?? "Nothing from phone")
            .multilineTextAlignment(.center)
            .accessibilityIdentifier("phone-value")
          if let sendError = phoneSession.sendError {
            Text(sendError)
              .font(.footnote)
              .foregroundStyle(.red)
              .multilineTextAlignment(.center)
              .accessibilityIdentifier("watch-error")
          }
          Button("Send to phone") {
            phoneSession.send(Date.now.formatted(date: .omitted, time: .standard))
          }
          .disabled(!phoneSession.isActivated)
          .accessibilityIdentifier("send-to-phone-button")
        }
        .frame(maxWidth: .infinity)
        .padding()
      }
    }
  }
}

@Observable
final class PhoneSession: NSObject, WCSessionDelegate {
  var isActivated = false
  var valueFromPhone: String?
  var sendError: String?

  override init() {
    super.init()
    WCSession.default.delegate = self
    WCSession.default.activate()
  }

  func send(_ value: String) {
    do {
      try WCSession.default.updateApplicationContext(["value": value])
      sendError = nil
    } catch {
      sendError = error.localizedDescription
    }
  }

  func session(
    _ session: WCSession,
    activationDidCompleteWith activationState: WCSessionActivationState,
    error: Error?
  ) {
    let activated = error == nil && activationState == .activated
    let value = activated ? session.receivedApplicationContext["value"] as? String : nil
    let errorMessage = error?.localizedDescription
    DispatchQueue.main.async {
      self.isActivated = activated
      if let errorMessage {
        self.sendError = errorMessage
      } else if activated {
        self.sendError = nil
      }
      if let value { self.valueFromPhone = value }
    }
  }

  func session(_ session: WCSession, didReceiveApplicationContext applicationContext: [String: Any]) {
    guard let value = applicationContext["value"] as? String else { return }
    DispatchQueue.main.async { self.valueFromPhone = value }
  }
}
