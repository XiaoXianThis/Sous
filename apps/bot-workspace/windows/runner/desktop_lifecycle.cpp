#include "desktop_lifecycle.h"

#include <flutter/method_result_functions.h>
#include <flutter/standard_method_codec.h>

#include "flutter_window.h"
#include "tray_icon.h"

namespace {

constexpr const wchar_t kTaskbarCreatedMessageName[] = L"TaskbarCreated";
constexpr const char kLifecycleChannel[] = "bot_workspace/desktop_lifecycle";
constexpr const char kShutdownMethod[] = "shutdown";

}  // namespace

DesktopLifecycle::DesktopLifecycle()
    : taskbar_created_message_(
          ::RegisterWindowMessageW(kTaskbarCreatedMessageName)) {}

DesktopLifecycle::~DesktopLifecycle() {
  // The window can still receive WM_* messages during its own destruction;
  // never leave it holding a pointer to a destroyed lifecycle.
  if (window_ != nullptr) {
    window_->SetLifecycle(nullptr);
  }
  tray_.reset();
  channel_.reset();
}

void DesktopLifecycle::Attach(FlutterWindow* window) {
  window_ = window;

  const HWND hwnd = window->GetHandle();
  if (hwnd != nullptr) {
    tray_ = std::make_unique<TrayIcon>(hwnd);
    tray_->Add();
  }

  flutter::FlutterEngine* engine = window->engine();
  if (engine != nullptr && engine->messenger() != nullptr) {
    channel_ = std::make_unique<flutter::MethodChannel<flutter::EncodableValue>>(
        engine->messenger(), kLifecycleChannel,
        &flutter::StandardMethodCodec::GetInstance());
  }
}

bool DesktopLifecycle::HandleWindowMessage(HWND hwnd, UINT message,
                                           WPARAM wparam, LPARAM lparam,
                                           LRESULT* result) {
  if (message == WM_CLOSE && window_ != nullptr &&
      hwnd == window_->GetHandle()) {
    // Work continues in the Dart host; only the visible surface goes away.
    ::ShowWindow(hwnd, SW_HIDE);
    *result = 0;
    return true;
  }

  if (message == TrayIcon::kCallbackMessage) {
    const UINT command = tray_ ? tray_->HandleMessage(wparam, lparam) : 0;
    if (command == TrayIcon::kShowCommand) {
      RestoreWindow();
    } else if (command == TrayIcon::kExitCommand) {
      RequestExit();
    }
    *result = 0;
    return true;
  }

  if (taskbar_created_message_ != 0 && message == taskbar_created_message_) {
    if (tray_) {
      tray_->OnTaskbarCreated();
    }
    *result = 0;
    return true;
  }

  return false;
}

void DesktopLifecycle::RestoreWindow() {
  if (window_ != nullptr) {
    window_->RestoreAndFocus();
  }
}

void DesktopLifecycle::RequestExit() {
  // Coalesce repeated requests; Dart also collapses concurrent teardowns.
  if (exit_pending_ || channel_ == nullptr) {
    return;
  }
  exit_pending_ = true;

  auto result = std::make_unique<
      flutter::MethodResultFunctions<flutter::EncodableValue>>(
      [this](const flutter::EncodableValue*) { OnShutdownResult(true); },
      [this](const std::string&, const std::string&,
             const flutter::EncodableValue*) { OnShutdownResult(false); },
      [this]() { OnShutdownResult(false); });
  channel_->InvokeMethod(kShutdownMethod, nullptr, std::move(result));
}

void DesktopLifecycle::OnShutdownResult(bool succeeded) {
  if (!exit_pending_) {
    return;
  }
  exit_pending_ = false;
  if (!succeeded) {
    // Window, tray icon and engine stay alive; the user can retry the exit.
    return;
  }
  if (tray_) {
    tray_->Remove();
  }
  ::PostQuitMessage(0);
}
