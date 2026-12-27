import SwiftUI
import UIKit

@main
final class PreviewApp: UIResponder, UIApplicationDelegate {
    func application(_ application: UIApplication, configurationForConnecting session: UISceneSession,
                     options: UIScene.ConnectionOptions) -> UISceneConfiguration {
        let config = UISceneConfiguration(name: nil, sessionRole: session.role)
        config.delegateClass = PreviewScene.self
        return config
    }
}

final class PreviewScene: UIResponder, UIWindowSceneDelegate {
    func scene(_ scene: UIScene, willConnectTo session: UISceneSession, options: UIScene.ConnectionOptions) {
        do {
            try capture()
            exit(0)
        } catch {
            FileHandle.standardError.write(Data(error.localizedDescription.utf8))
            exit(1)
        }
    }

    private func capture() throws {
        let args = CommandLine.arguments
        let index = Int(args[1])!
        let previews = repoGoPreviews()
        let folder = URL(fileURLWithPath: FileManager.default.currentDirectoryPath)
        try JSONEncoder().encode(previews.map { $0.0 }).write(to: folder.appendingPathComponent("names.json"))
        guard previews.indices.contains(index) else { return }

        let bounds = CGRect(x: 0, y: 0, width: Double(args[2])!, height: Double(args[3])!)
        let style: ColorScheme = args[4] == "dark" ? .dark : .light
        let view = previews[index].1()
            .environment(\.horizontalSizeClass, bounds.width < 600 ? .compact : .regular)
            .environment(\.colorScheme, style)
        let controller = UIHostingController(rootView: view)
        controller.overrideUserInterfaceStyle = style == .dark ? .dark : .light
        controller.view.frame = bounds
        controller.view.layoutIfNeeded()
        let format = UIGraphicsImageRendererFormat()
        format.scale = 2
        var drawn = false
        let data = UIGraphicsImageRenderer(bounds: bounds, format: format).pngData { _ in
            drawn = controller.view.drawHierarchy(in: bounds, afterScreenUpdates: true)
        }
        guard drawn else { throw CocoaError(.fileWriteUnknown) }
        try data.write(to: folder.appendingPathComponent("view.png"))
    }
}
