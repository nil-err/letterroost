import Combine
import Foundation
import Sparkle

/// macOS Sparkle 2 updater wrapper.
/// Starts `SPUStandardUpdaterController` only when running inside a `.app` bundle with a valid
/// HTTPS `SUFeedURL` and 32-byte Ed25519 `SUPublicEDKey` in `Info.plist`.
@MainActor
@Observable
public final class SparkleUpdaterController {
    private let controller: SPUStandardUpdaterController?
    private var cancellables: Set<AnyCancellable> = []

    public private(set) var canCheckForUpdates = false
    public private(set) var automaticallyChecksForUpdates = false

    public var isConfigured: Bool { controller != nil }

    public init(bundle: Bundle = .main) {
        guard bundle.bundleURL.pathExtension == "app",
              NSClassFromString("XCTestCase") == nil,
              SparkleUpdateConfiguration.validate(
                  feedURLString: bundle.object(forInfoDictionaryKey: "SUFeedURL") as? String,
                  publicEDKeyString: bundle.object(forInfoDictionaryKey: "SUPublicEDKey") as? String
              ) != nil else {
            self.controller = nil
            return
        }

        let driver = SPUStandardUpdaterController(
            startingUpdater: true,
            updaterDelegate: nil,
            userDriverDelegate: nil
        )
        self.controller = driver
        self.canCheckForUpdates = driver.updater.canCheckForUpdates
        self.automaticallyChecksForUpdates = driver.updater.automaticallyChecksForUpdates

        driver.updater.publisher(for: \.canCheckForUpdates)
            .sink { [weak self] value in
                Task { @MainActor [weak self] in
                    self?.canCheckForUpdates = value
                }
            }
            .store(in: &cancellables)

        driver.updater.publisher(for: \.automaticallyChecksForUpdates)
            .sink { [weak self] value in
                Task { @MainActor [weak self] in
                    self?.automaticallyChecksForUpdates = value
                }
            }
            .store(in: &cancellables)
    }

    public func checkForUpdates() {
        controller?.checkForUpdates(nil)
    }

    public func setAutomaticallyChecksForUpdates(_ enabled: Bool) {
        controller?.updater.automaticallyChecksForUpdates = enabled
    }
}
