import ExpoModulesCore
import StoreKit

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

    AsyncFunction("startStoreUpdate") { (_: String) async throws in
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
  let count = max(leftParts.count, rightParts.count)
  for index in 0..<count {
    let leftPart = index < leftParts.count ? leftParts[index] : 0
    let rightPart = index < rightParts.count ? rightParts[index] : 0
    if leftPart != rightPart {
      return leftPart < rightPart ? .orderedAscending : .orderedDescending
    }
  }
  return .orderedSame
}

// NOTE: without a country, the lookup only searches the US store, and it takes the
// storefront's alpha-3 code as alpha-2. The timestamp skips the CDN, which caches
// lookups for up to a day
private func lookUpStoreApp() async throws -> StoreApp? {
  let storefrontCountryCode = await Storefront.current?.countryCode
  var components = URLComponents(string: "https://itunes.apple.com/lookup")!
  var queryItems = [
    URLQueryItem(name: "bundleId", value: Bundle.main.bundleIdentifier),
    URLQueryItem(name: "timestamp", value: String(Date().timeIntervalSince1970)),
  ]
  if let country = storefrontCountryCode.flatMap({ Locale(identifier: "und_\($0)").region?.identifier }) {
    queryItems.append(URLQueryItem(name: "country", value: country))
  }
  components.queryItems = queryItems
  let (data, response) = try await URLSession.shared.data(from: components.url!)
  guard let httpResponse = response as? HTTPURLResponse, httpResponse.statusCode == 200 else {
    throw Exception(name: "LookupFailed", description: "App Store lookup failed")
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
