import ExpoModulesCore
import WatchConnectivity

public class WatchModule: Module {
  private var sessionDelegate: WatchSessionDelegate?

  public func definition() -> ModuleDefinition {
    Name("Watch")

    Events("onApplicationContext", "onReachabilityChange")

    Constant("isSupported") { WCSession.isSupported() }

    Property("isReachable") { WCSession.default.isReachable }

    Property("receivedApplicationContext") { WCSession.default.receivedApplicationContext }

    OnCreate {
      guard WCSession.isSupported() else { return }
      let delegate = WatchSessionDelegate(module: self)
      self.sessionDelegate = delegate
      WCSession.default.delegate = delegate
      WCSession.default.activate()
    }

    OnDestroy {
      guard let delegate = self.sessionDelegate else { return }
      if WCSession.default.delegate === delegate { WCSession.default.delegate = nil }
      delegate.invalidate()
      self.sessionDelegate = nil
    }

    AsyncFunction("updateApplicationContext") { (context: [String: Any]) in
      guard let delegate = self.sessionDelegate else { throw CancellationError() }
      try await delegate.waitForActivation()
      try WCSession.default.updateApplicationContext(context)
    }
  }
}

private final class WatchSessionDelegate: NSObject, WCSessionDelegate {
  private weak var module: WatchModule?
  private let activationLock = NSLock()
  private var activationError: Error?
  private var activationWaiters: [CheckedContinuation<Void, Error>] = []
  private var isInvalidated = false

  init(module: WatchModule) {
    self.module = module
  }

  deinit {
    invalidate()
  }

  func invalidate() {
    let waiters = activationLock.withLock {
      isInvalidated = true
      defer { activationWaiters.removeAll() }
      return activationWaiters
    }
    waiters.forEach { $0.resume(throwing: CancellationError()) }
  }

  // NOTE: sends fail until the session activates, at launch and while switching watches
  func waitForActivation() async throws {
    try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
      let outcome: Result<Void, Error>? = activationLock.withLock {
        if isInvalidated { return .failure(CancellationError()) }
        if WCSession.default.activationState == .activated { return .success(()) }
        if let activationError { return .failure(activationError) }
        activationWaiters.append(continuation)
        return nil
      }
      if let outcome { continuation.resume(with: outcome) }
    }
  }

  // NOTE: both read empty before activation, and activating doesn't count as a change
  func session(
    _ session: WCSession,
    activationDidCompleteWith activationState: WCSessionActivationState,
    error: Error?
  ) {
    // NOTE: completes as .inactive when switching watches, and sessionDidDeactivate reactivates
    let (activated, waiters) = activationLock.withLock {
      () -> (Bool, [CheckedContinuation<Void, Error>]) in
      activationError = error
      guard !isInvalidated, error != nil || activationState == .activated else { return (false, []) }
      defer { activationWaiters.removeAll() }
      return (error == nil, activationWaiters)
    }
    if let error {
      waiters.forEach { $0.resume(throwing: error) }
      return
    }
    guard activated else { return }
    waiters.forEach { $0.resume() }
    module?.sendEvent("onReachabilityChange", ["isReachable": session.isReachable])
    module?.sendEvent("onApplicationContext", session.receivedApplicationContext)
  }

  func sessionDidBecomeInactive(_ session: WCSession) {}

  // NOTE: reactivates for the new watch when the user switches watches
  func sessionDidDeactivate(_ session: WCSession) {
    activationLock.withLock { activationError = nil }
    session.activate()
  }

  func sessionReachabilityDidChange(_ session: WCSession) {
    module?.sendEvent("onReachabilityChange", ["isReachable": session.isReachable])
  }

  func session(_ session: WCSession, didReceiveApplicationContext applicationContext: [String: Any]) {
    module?.sendEvent("onApplicationContext", applicationContext)
  }
}
