#include <flutter/dart_project.h>
#include <flutter/flutter_view_controller.h>
#include <windows.h>

#include <cstdlib>
#include <filesystem>
#include <string>
#include <utility>
#include <vector>

#include "desktop_lifecycle.h"
#include "flutter_window.h"
#include "single_instance.h"
#include "utils.h"

namespace {

// Assets live next to the executable in an installed app; do not depend on
// the working directory of whoever launched it.
std::wstring AssetsDirectory() {
  std::vector<wchar_t> executable(MAX_PATH);
  DWORD length = ::GetModuleFileNameW(nullptr, executable.data(),
                                      static_cast<DWORD>(executable.size()));
  while (length == executable.size()) {
    executable.resize(executable.size() * 2);
    length = ::GetModuleFileNameW(nullptr, executable.data(),
                                  static_cast<DWORD>(executable.size()));
  }
  if (length == 0) {
    return std::wstring();
  }
  return (std::filesystem::path(executable.data()).parent_path() / L"data")
      .wstring();
}

}  // namespace

int APIENTRY wWinMain(_In_ HINSTANCE instance, _In_opt_ HINSTANCE prev,
                      _In_ wchar_t* command_line, _In_ int show_command) {
  // Claim the data-directory slot before any Dart engine starts.
  SingleInstance single_instance;
  if (!single_instance.is_first()) {
    // A duplicate start must exit silently for GUI, CI and agent launches.
    if (single_instance.status() == SingleInstance::Status::kError) {
      ::OutputDebugStringW(
          (L"Bot Workspace cannot start: " + single_instance.error() + L"\n")
              .c_str());
      return EXIT_FAILURE;
    }
    return EXIT_SUCCESS;
  }

  // COM is used by the engine and by the shell APIs behind the tray icon.
  ::CoInitializeEx(nullptr, COINIT_APARTMENTTHREADED);

  const std::wstring assets = AssetsDirectory();
  if (assets.empty()) {
    ::CoUninitialize();
    return EXIT_FAILURE;
  }
  flutter::DartProject project(assets);

  std::vector<std::string> command_line_arguments = GetCommandLineArguments();
  project.set_dart_entrypoint_arguments(std::move(command_line_arguments));

  FlutterWindow window(project);
  Win32Window::Point origin(10, 10);
  Win32Window::Size size(1280, 720);
  if (!window.Create(L"Bot Workspace", origin, size)) {
    window.Destroy();
    ::CoUninitialize();
    return EXIT_FAILURE;
  }

  {
    DesktopLifecycle lifecycle;
    lifecycle.Attach(&window);
    window.SetLifecycle(&lifecycle);

    ::MSG msg;
    while (::GetMessage(&msg, nullptr, 0, 0)) {
      ::TranslateMessage(&msg);
      ::DispatchMessage(&msg);
    }
    // Leaving this scope unhooks the method channel and drops the tray icon
    // while the Flutter engine and COM are still alive.
  }

  // Destroy the window while the FlutterWindow object is whole. The base
  // destructor cannot dispatch virtual OnDestroy to FlutterWindow once the
  // derived lifetime has ended, and the engine must be torn down before COM.
  window.Destroy();
  ::CoUninitialize();
  return EXIT_SUCCESS;
}
