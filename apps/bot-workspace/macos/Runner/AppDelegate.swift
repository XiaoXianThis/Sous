import Cocoa
import Darwin
import FlutterMacOS

private let lifecycleChannelName = "bot_workspace/desktop_lifecycle"
private let dataDirectoryEnvironmentKey = "BOT_WORKSPACE_DATA_DIR"
private let appBundleIdentifier = "dev.botworkspace.botWorkspace"

private enum SingleInstanceState {
  case acquired
  case alreadyRunning
  case failed
}

/// Resolves the same app-data directory Dart uses: the explicit absolute
/// override, or Application Support / bundle ID as path_provider does on macOS.
private enum AppDataDirectory {
  static func resolved() -> String? {
    if let value = getenv(dataDirectoryEnvironmentKey) {
      guard let override = String(validatingUTF8: value),
            !override.isEmpty,
            override.hasPrefix("/") else {
        NSLog("bot_workspace: BOT_WORKSPACE_DATA_DIR must be an absolute path")
        return nil
      }
      return URL(fileURLWithPath: override).standardizedFileURL.path
    }
    let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask).first
      ?? URL(fileURLWithPath: NSHomeDirectory()).appendingPathComponent("Library/Application Support")
    return base.appendingPathComponent(appBundleIdentifier).standardizedFileURL.path
  }
}

/// Holds an advisory lock for the lifetime of the process. Acquired in main()
/// before the nib loads, so no Flutter engine is created for a duplicate.
private enum SingleInstance {
  // Kept open until process exit; releasing it means another instance may run.
  private static var lockDescriptor: Int32 = -1

  static func acquire() -> SingleInstanceState {
    guard let directory = AppDataDirectory.resolved() else {
      return .failed
    }
    do {
      try FileManager.default.createDirectory(atPath: directory, withIntermediateDirectories: true)
    } catch {
      NSLog("bot_workspace: cannot create app-data directory \(directory): \(error)")
      return .failed
    }
    let lockPath = (directory as NSString).appendingPathComponent(".instance.lock")
    let descriptor = open(lockPath, O_CREAT | O_RDWR | O_CLOEXEC, mode_t(0o600))
    guard descriptor >= 0 else {
      NSLog("bot_workspace: cannot open instance lock \(lockPath): errno \(errno)")
      return .failed
    }
    errno = 0
    if flock(descriptor, LOCK_EX | LOCK_NB) != 0 {
      let failure = errno
      close(descriptor)
      // Only contention is a duplicate; every other failure refuses to start.
      if failure == EWOULDBLOCK || failure == EAGAIN {
        return .alreadyRunning
      }
      NSLog("bot_workspace: cannot lock \(lockPath): errno \(failure)")
      return .failed
    }
    lockDescriptor = descriptor
    return .acquired
  }
}

@main
enum BotWorkspaceMain {
  static func main() {
    switch SingleInstance.acquire() {
    case .acquired:
      break
    case .alreadyRunning:
      NSLog("bot_workspace: another instance owns this app-data directory")
      exit(0)
    case .failed:
      exit(2)
    }
    NSApplicationMain(CommandLine.argc, CommandLine.unsafeArgv)
  }
}

class AppDelegate: FlutterAppDelegate {
  private var statusItem: NSStatusItem?
  private var lifecycleChannel: FlutterMethodChannel?
  private var quitPending = false

  override func awakeFromNib() {
    super.awakeFromNib()
    installStatusItem()
  }

  // Hiding a window must not stop background work.
  override func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool {
    return false
  }

  override func applicationSupportsSecureRestorableState(_ app: NSApplication) -> Bool {
    return true
  }

  override func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
    if !flag {
      restoreMainWindow()
    }
    return true
  }

  // This app owns termination: FlutterAppDelegate's implementation would start
  // a parallel engine termination request, so super is intentionally not called.
  // Cocoa waits for the reply; a failed shutdown cancels and permits a retry.
  override func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
    if quitPending {
      return .terminateLater
    }
    guard let channel = lifecycleChannelForShutdown() else {
      NSLog("bot_workspace: shutdown channel unavailable; cancelling quit")
      return .terminateCancel
    }
    quitPending = true
    channel.invokeMethod("shutdown", arguments: nil) { [weak self] result in
      DispatchQueue.main.async {
        guard let self else { return }
        let succeeded = Self.shutdownSucceeded(result)
        if !succeeded {
          self.quitPending = false
        }
        NSApp.reply(toApplicationShouldTerminate: succeeded)
      }
    }
    return .terminateLater
  }

  private static func shutdownSucceeded(_ result: Any?) -> Bool {
    if let error = result as? FlutterError {
      NSLog("bot_workspace: shutdown failed (\(error.code)): \(error.message ?? "unknown")")
      return false
    }
    // FlutterChannels.h: `extern NSObject const* FlutterMethodNotImplemented;`
    if let object = result as? NSObject, object === FlutterMethodNotImplemented {
      return false
    }
    return true
  }

  private func lifecycleChannelForShutdown() -> FlutterMethodChannel? {
    if let channel = lifecycleChannel {
      return channel
    }
    guard let controller = mainFlutterWindow?.contentViewController as? FlutterViewController else {
      return nil
    }
    let registrar = controller.registrar(forPlugin: "bot_workspace.desktop_lifecycle_host")
    let channel = FlutterMethodChannel(name: lifecycleChannelName, binaryMessenger: registrar.messenger)
    lifecycleChannel = channel
    return channel
  }

  private func installStatusItem() {
    let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    let displayName = Bundle.main.object(forInfoDictionaryKey: "CFBundleDisplayName") as? String ?? "Bot Workspace"
    item.button?.title = displayName
    item.button?.toolTip = "\(displayName) — Restore / Quit"
    let menu = NSMenu()
    let restore = NSMenuItem(title: "Restore", action: #selector(restoreFromStatusItem(_:)), keyEquivalent: "")
    restore.target = self
    let quit = NSMenuItem(title: "Quit \(displayName)", action: #selector(quitFromStatusItem(_:)), keyEquivalent: "q")
    quit.target = self
    menu.addItem(restore)
    menu.addItem(NSMenuItem.separator())
    menu.addItem(quit)
    item.menu = menu
    statusItem = item
  }

  private func restoreMainWindow() {
    NSApp.activate(ignoringOtherApps: true)
    mainFlutterWindow?.makeKeyAndOrderFront(nil)
  }

  @objc private func restoreFromStatusItem(_ sender: NSMenuItem) {
    restoreMainWindow()
  }

  @objc private func quitFromStatusItem(_ sender: NSMenuItem) {
    NSApp.terminate(nil)
  }
}
