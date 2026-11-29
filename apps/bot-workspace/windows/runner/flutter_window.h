#ifndef RUNNER_FLUTTER_WINDOW_H_
#define RUNNER_FLUTTER_WINDOW_H_

#include <flutter/dart_project.h>
#include <flutter/flutter_view_controller.h>

#include <memory>

#include "win32_window.h"

class DesktopLifecycle;

// A window that does nothing but host a Flutter view.
class FlutterWindow : public Win32Window {
 public:
  // Creates a new FlutterWindow hosting a Flutter view running |project|.
  explicit FlutterWindow(const flutter::DartProject& project);
  virtual ~FlutterWindow();

  // Connects native lifecycle handling after the window and engine exist.
  void SetLifecycle(DesktopLifecycle* lifecycle) { lifecycle_ = lifecycle; }

  // Returns the engine, or nullptr before it is created.
  flutter::FlutterEngine* engine() const {
    return flutter_controller_ ? flutter_controller_->engine() : nullptr;
  }

  // Shows the window (restoring it when minimized) and gives it focus.
  void RestoreAndFocus();

 protected:
  // Win32Window:
  bool OnCreate() override;
  void OnDestroy() override;
  LRESULT MessageHandler(HWND window, UINT const message, WPARAM const wparam,
                         LPARAM const lparam) noexcept override;

 private:
  // The project to run.
  flutter::DartProject project_;

  // The Flutter instance hosted by this window.
  std::unique_ptr<flutter::FlutterViewController> flutter_controller_;
  DesktopLifecycle* lifecycle_ = nullptr;
};

#endif  // RUNNER_FLUTTER_WINDOW_H_
