#ifndef RUNNER_DESKTOP_LIFECYCLE_H_
#define RUNNER_DESKTOP_LIFECYCLE_H_

#include <windows.h>

#include <memory>

#include <flutter/encodable_value.h>
#include <flutter/method_channel.h>

class FlutterWindow;
class TrayIcon;

// Connects the native window lifecycle to the Dart lifecycle channel:
// WM_CLOSE only hides the window, the tray can show it again, and only an
// explicit exit asks Dart to shut down before ending the message loop.
class DesktopLifecycle {
 public:
  DesktopLifecycle();
  ~DesktopLifecycle();

  DesktopLifecycle(const DesktopLifecycle&) = delete;
  DesktopLifecycle& operator=(const DesktopLifecycle&) = delete;

  // Must be called after the Flutter window and its engine are created.
  void Attach(FlutterWindow* window);

  // Returns true when the message was handled by the lifecycle.
  bool HandleWindowMessage(HWND window, UINT message, WPARAM wparam,
                           LPARAM lparam, LRESULT* result);

 private:
  void RequestExit();
  void OnShutdownResult(bool succeeded);
  void RestoreWindow();

  FlutterWindow* window_ = nullptr;
  std::unique_ptr<TrayIcon> tray_;
  std::unique_ptr<flutter::MethodChannel<flutter::EncodableValue>> channel_;
  UINT taskbar_created_message_ = 0;
  bool exit_pending_ = false;
};

#endif  // RUNNER_DESKTOP_LIFECYCLE_H_
