#include "tray_icon.h"

#include <shellapi.h>

#include <cwchar>

#include "resource.h"

namespace {

constexpr const wchar_t kTooltip[] = L"Bot Workspace";
constexpr const wchar_t kShowLabel[] = L"Show Bot Workspace";
constexpr const wchar_t kExitLabel[] = L"Exit";
constexpr UINT kIconId = 1;

NOTIFYICONDATAW MakeIconData(HWND window) {
  NOTIFYICONDATAW data{};
  data.cbSize = static_cast<DWORD>(sizeof(data));
  data.hWnd = window;
  data.uID = kIconId;
  data.uFlags = NIF_ICON | NIF_MESSAGE | NIF_TIP;
  data.uCallbackMessage = TrayIcon::kCallbackMessage;
  data.hIcon = ::LoadIconW(::GetModuleHandleW(nullptr),
                           MAKEINTRESOURCEW(IDI_APP_ICON));
  ::wcscpy_s(data.szTip, kTooltip);
  return data;
}

}  // namespace

TrayIcon::TrayIcon(HWND window) : window_(window) {}

TrayIcon::~TrayIcon() { Remove(); }

void TrayIcon::Add() {
  if (added_ || window_ == nullptr) {
    return;
  }
  NOTIFYICONDATAW data = MakeIconData(window_);
  added_ = ::Shell_NotifyIconW(NIM_ADD, &data) != FALSE;
}

void TrayIcon::Remove() {
  if (!added_ || window_ == nullptr) {
    return;
  }
  NOTIFYICONDATAW data = MakeIconData(window_);
  ::Shell_NotifyIconW(NIM_DELETE, &data);
  added_ = false;
}

void TrayIcon::OnTaskbarCreated() {
  added_ = false;
  Add();
}

UINT TrayIcon::HandleMessage(WPARAM wparam, LPARAM lparam) {
  switch (static_cast<UINT>(lparam)) {
    case WM_LBUTTONDBLCLK:
      return kShowCommand;
    case WM_RBUTTONUP: {
      HMENU menu = ::CreatePopupMenu();
      if (menu == nullptr) {
        return 0;
      }
      ::AppendMenuW(menu, MF_STRING, kShowCommand, kShowLabel);
      ::AppendMenuW(menu, MF_STRING, kExitCommand, kExitLabel);
      POINT cursor{};
      ::GetCursorPos(&cursor);
      ::SetForegroundWindow(window_);
      const UINT selected = ::TrackPopupMenuEx(
          menu, TPM_RETURNCMD | TPM_NONOTIFY | TPM_RIGHTBUTTON, cursor.x,
          cursor.y, window_, nullptr);
      ::DestroyMenu(menu);
      // Let the next click outside dismiss the temporary popup menu.
      ::PostMessageW(window_, WM_NULL, 0, 0);
      return selected;
    }
    default:
      return 0;
  }
}
