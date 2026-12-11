import ExpoModulesCore
import WatchConnectivity

private let watchUnavailableCode = "ERR_WATCH_UNAVAILABLE"
private let watchUnavailableMessage = "Watch module is not active"

public class WatchModule: Module {
  private let delegateLock = NSLock()
  private var sessionDelegate: WatchSessionDelegate?

  public func definition() -> ModuleDefinition {
    Name("Watch")

    Events("onApplicationContext", "onReachabilityChange")

    Constant("isSupported") { WCSession.isSupported() }

    Property("isReachable") { WCSession.default.isReachable }

    Property("receivedApplicationContext") { WCSession.default.receivedApplicationContext }

    OnCreate {
      guard WCSession.isSupported() else { return }
      (WCSession.default.delegate as? WatchSessionDelegate)?.invalidate()
      let delegate = WatchSessionDelegate(module: self)
      WCSession.default.delegate = delegate
      self.delegateLock.withLock { self.sessionDelegate = delegate }
      WCSession.default.activate()
    }

    OnDestroy {
      let delegate = self.delegateLock.withLock {
        defer { self.sessionDelegate = nil }
        return self.sessionDelegate
      }
      delegate?.invalidate()
    }

    AsyncFunction("updateApplicationContext") { (context: [String: Any], promise: Promise) in
      guard let delegate = self.delegateLock.withLock({ self.sessionDelegate }) else {
        promise.reject(watchUnavailableCode, watchUnavailableMessage)
        return
      }
      delegate.updateApplicationContext(context, promise: promise)
    }
  }
}

private final class WatchSessionDelegate: NSObject, WCSessionDelegate {
  private struct PendingContextUpdate {
    let context: [String: Any]
    let promise: Promise
  }

  private weak var module: WatchModule?
  private let activationLock = NSLock()
  private var activationError: Error?
  private var activationWaiters: [PendingContextUpdate] = []
  private var isInvalidated = false

  init(module: WatchModule) {
    self.module = module
  }

  deinit {
    invalidate()
  }

  func invalidate() {
    let waiters: [PendingContextUpdate] = activationLock.withLock {
      guard !isInvalidated else { return [] }
      isInvalidated = true
      if WCSession.default.delegate === self { WCSession.default.delegate = nil }
      defer { activationWaiters.removeAll() }
      return activationWaiters
    }
    waiters.forEach { $0.promise.reject(watchUnavailableCode, watchUnavailableMessage) }
  }

  // NOTE: sends fail until the session activates, at launch and while switching watches
  func updateApplicationContext(_ context: [String: Any], promise: Promise) {
    enum Action {
      case send
      case reject(Error)
      case unavailable
      case queued
    }

    let action: Action = activationLock.withLock {
      if isInvalidated { return .unavailable }
      if WCSession.default.activationState == .activated { return .send }
      if let activationError { return .reject(activationError) }
      activationWaiters.append(PendingContextUpdate(context: context, promise: promise))
      return .queued
    }

    switch action {
    case .send:
      sendApplicationContext(context, to: WCSession.default, promise: promise)
    case .reject(let error):
      promise.reject(error)
    case .unavailable:
      promise.reject(watchUnavailableCode, watchUnavailableMessage)
    case .queued:
      break
    }
  }

  private func sendApplicationContext(
    _ context: [String: Any],
    to session: WCSession,
    promise: Promise
  ) {
    do {
      try session.updateApplicationContext(context)
      promise.resolve()
    } catch {
      promise.reject(error)
    }
  }

  // NOTE: both read empty before activation, and activating doesn't count as a change
  func session(
    _ session: WCSession,
    activationDidCompleteWith activationState: WCSessionActivationState,
    error: Error?
  ) {
    // NOTE: completes as .inactive when switching watches, and sessionDidDeactivate reactivates
    let (activated, waiters): (Bool, [PendingContextUpdate]) = activationLock.withLock {
      activationError = error
      guard !isInvalidated, error != nil || activationState == .activated else { return (false, []) }
      defer { activationWaiters.removeAll() }
      return (error == nil, activationWaiters)
    }
    if let error {
      waiters.forEach { $0.promise.reject(error) }
      return
    }
    guard activated else { return }
    waiters.forEach { sendApplicationContext($0.context, to: session, promise: $0.promise) }
    module?.sendEvent("onReachabilityChange", ["isReachable": session.isReachable])
    module?.sendEvent("onApplicationContext", session.receivedApplicationContext)
  }

  func sessionDidBecomeInactive(_ session: WCSession) {}

  // NOTE: reactivates for the new watch when the user switches watches
  func sessionDidDeactivate(_ session: WCSession) {
    let shouldReactivate = activationLock.withLock {
      guard !isInvalidated else { return false }
      activationError = nil
      return true
    }
    if shouldReactivate { session.activate() }
  }

  func sessionReachabilityDidChange(_ session: WCSession) {
    module?.sendEvent("onReachabilityChange", ["isReachable": session.isReachable])
  }

  func session(_ session: WCSession, didReceiveApplicationContext applicationContext: [String: Any]) {
    module?.sendEvent("onApplicationContext", applicationContext)
  }
}
