import ExpoModulesCore
import StoreKit

private enum UpdateMode: String, Enumerable {
  case flexible
  case immediate
}

public class StoreUpdatesModule: Module {
  private let productViewControllerDelegate = ProductViewControllerDelegate()

  public func definition() -> ModuleDefinition {
    Name("StoreUpdates")

    AsyncFunction("checkForStoreUpdate") { () async throws -> [String: Any] in
      guard let storeApp = try await lookUpStoreApp() else { return ["available": false] }
      guard let installedVersion = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String else {
        throw Exception(name: "MissingVersion", description: "Missing CFBundleShortVersionString")
      }
      let systemVersion = await UIDevice.current.systemVersion
      let available =
        compareVersions(storeApp.version, installedVersion) == .orderedDescending
        && compareVersions(systemVersion, storeApp.minimumOsVersion) != .orderedAscending
      return ["available": available, "storeVersion": storeApp.version]
    }

    AsyncFunction("startStoreUpdate") { (_: UpdateMode) async throws in
      guard let storeApp = try await lookUpStoreApp() else {
        throw Exception(name: "NotInAppStore", description: "This app isn't in the App Store")
      }
      try await Task { @MainActor in
        let productViewController = SKStoreProductViewController()
        productViewController.delegate = self.productViewControllerDelegate
        let loaded = try await productViewController.loadProduct(withParameters: [
          SKStoreProductParameterITunesItemIdentifier: storeApp.trackId
        ])
        guard loaded else {
          throw Exception(name: "StorePageNotLoaded", description: "The App Store page didn't load")
        }
        guard let presenter = self.appContext?.utilities?.currentViewController() else {
          throw Exception(name: "NoViewController", description: "No view controller available to present the App Store page")
        }
        presenter.present(productViewController, animated: true)
      }.value
    }
  }
}

private class ProductViewControllerDelegate: NSObject, SKStoreProductViewControllerDelegate {
  func productViewControllerDidFinish(_ viewController: SKStoreProductViewController) {
    viewController.dismiss(animated: true)
  }
}

private func compareVersions(_ left: String, _ right: String) -> ComparisonResult {
  let leftParts = left.split(separator: ".").map { Int($0) ?? 0 }
  let rightParts = right.split(separator: ".").map { Int($0) ?? 0 }
  for index in 0..<max(leftParts.count, rightParts.count) {
    let (leftPart, rightPart) = (index < leftParts.count ? leftParts[index] : 0, index < rightParts.count ? rightParts[index] : 0)
    if leftPart != rightPart { return leftPart < rightPart ? .orderedAscending : .orderedDescending }
  }
  return .orderedSame
}

// NOTE: lookup needs alpha-2 country (without it, only searches US); timestamp skips the 1-day CDN cache
private func lookUpStoreApp() async throws -> StoreApp? {
  var components = URLComponents(string: "https://itunes.apple.com/lookup")!
  var queryItems = [
    URLQueryItem(name: "bundleId", value: Bundle.main.bundleIdentifier),
    URLQueryItem(name: "timestamp", value: String(Date().timeIntervalSince1970)),
  ]
  if let storefrontCode = await Storefront.current?.countryCode,
     let country = storefrontCode == "XKS" ? "XK" : Locale(identifier: "und_\(storefrontCode)").region?.identifier
  {
    queryItems.append(URLQueryItem(name: "country", value: country))
  }
  components.queryItems = queryItems
  let (data, response) = try await URLSession.shared.data(from: components.url!)
  guard let httpResponse = response as? HTTPURLResponse, (200..<300).contains(httpResponse.statusCode) else {
    let statusCode = (response as? HTTPURLResponse)?.statusCode
    throw Exception(
      name: "LookupFailed",
      description: statusCode.map { "App Store lookup failed with HTTP \($0)" } ?? "App Store lookup failed"
    )
  }
  return try JSONDecoder().decode(LookupResponse.self, from: data).results.first
}

private struct LookupResponse: Decodable {
  let results: [StoreApp]
}

private struct StoreApp: Decodable {
  let trackId: Int
  let version: String
  let minimumOsVersion: String
}
