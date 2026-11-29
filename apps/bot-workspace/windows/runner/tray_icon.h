#ifndef RUNNER_TRAY_ICON_H_
#define RUNNER_TRAY_ICON_H_

#include <windows.h>

// Owns the taskbar icon that represents Bot Workspace while the Flutter
// window is hidden. The icon is always removed when this object is destroyed.
class TrayIcon {
 public:
  static constexpr UINT kCallbackMessage = WM_APP + 1;
  static constexpr UINT kShowCommand = 1;
  static constexpr UINT kExitCommand = 2;

  explicit TrayIcon(HWND window);
  ~TrayIcon();

  TrayIcon(const TrayIcon&) = delete;
  TrayIcon& operator=(const TrayIcon&) = delete;

  void Add();
  void Remove();

  // Explorer rebuilds the tray on restart and drops existing icons.
  void OnTaskbarCreated();

  // Handles the callback message and returns the selected command, or 0.
  UINT HandleMessage(WPARAM wparam, LPARAM lparam);

 private:
  HWND window_ = nullptr;
  bool added_ = false;
};

#endif  // RUNNER_TRAY_ICON_H_
