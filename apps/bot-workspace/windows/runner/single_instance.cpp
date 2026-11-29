#include "single_instance.h"

#include <objbase.h>
#include <shellapi.h>
#include <shlobj.h>

#include <algorithm>
#include <cwctype>
#include <vector>

namespace {

constexpr const wchar_t kDataDirVariable[] = L"BOT_WORKSPACE_DATA_DIR";
// Matches path_provider_windows: RoamingAppData + CompanyName + ProductName,
// which come from Runner.rc in this app.
constexpr const wchar_t kCompanyName[] = L"dev.botworkspace";
constexpr const wchar_t kProductName[] = L"bot_workspace";
constexpr const wchar_t kLockFileName[] = L"BOT_WORKSPACE.lock";

std::wstring ConfiguredDirectory() {
  const DWORD length = ::GetEnvironmentVariableW(kDataDirVariable, nullptr, 0);
  if (length == 0) {
    return std::wstring();
  }
  std::vector<wchar_t> buffer(length);
  if (::GetEnvironmentVariableW(kDataDirVariable, buffer.data(),
                                static_cast<DWORD>(buffer.size())) == 0) {
    return std::wstring();
  }
  return std::wstring(buffer.data());
}

std::wstring DefaultDirectory() {
  PWSTR roaming = nullptr;
  if (FAILED(::SHGetKnownFolderPath(FOLDERID_RoamingAppData, 0, nullptr,
                                    &roaming))) {
    return std::wstring();
  }
  std::wstring path(roaming);
  ::CoTaskMemFree(roaming);
  path += L"\\";
  path += kCompanyName;
  path += L"\\";
  path += kProductName;
  return path;
}

// An override must be a drive-absolute or UNC path; never silently resolve a
// relative value against the current working directory.
bool IsAbsolute(std::wstring path) {
  std::replace(path.begin(), path.end(), L'/', L'\\');
  if (path.size() >= 3 && std::iswalpha(static_cast<wint_t>(path[0])) &&
      path[1] == L':' && path[2] == L'\\') {
    return true;
  }
  if (path.size() > 2 && path[0] == L'\\' && path[1] == L'\\') {
    const std::wstring::size_type server_end = path.find(L'\\', 2);
    if (server_end != std::wstring::npos && server_end > 2 &&
        path.find_first_not_of(L'\\', server_end + 1) != std::wstring::npos) {
      return true;
    }
  }
  return false;
}

// Removes trailing separators and dot segments from an absolute path.
std::wstring Normalize(const std::wstring& input) {
  std::wstring path = input;
  std::replace(path.begin(), path.end(), L'/', L'\\');

  std::vector<wchar_t> buffer(MAX_PATH);
  DWORD length = ::GetFullPathNameW(path.c_str(),
                                    static_cast<DWORD>(buffer.size()),
                                    buffer.data(), nullptr);
  if (length == 0) {
    return std::wstring();
  }
  if (length >= buffer.size()) {
    buffer.resize(length);
    length = ::GetFullPathNameW(path.c_str(),
                                static_cast<DWORD>(buffer.size()),
                                buffer.data(), nullptr);
    if (length == 0 || length >= buffer.size()) {
      return std::wstring();
    }
  }
  std::wstring result(buffer.data(), length);
  while (result.size() > 3 && result.back() == L'\\') {
    result.pop_back();
  }
  return result;
}

}  // namespace

void SingleInstance::Fail(const std::wstring& message) {
  status_ = Status::kError;
  error_ = message;
}

SingleInstance::SingleInstance() {
  const std::wstring configured = ConfiguredDirectory();
  const std::wstring source =
      configured.empty() ? DefaultDirectory() : configured;
  if (source.empty() || !IsAbsolute(source)) {
    Fail(L"Bot Workspace data directory is missing or not absolute");
    return;
  }

  data_directory_ = Normalize(source);
  if (data_directory_.empty() || !IsAbsolute(data_directory_)) {
    Fail(L"Bot Workspace data directory is invalid");
    return;
  }

  const DWORD attributes = ::GetFileAttributesW(data_directory_.c_str());
  const bool directory_ready =
      attributes != INVALID_FILE_ATTRIBUTES &&
      (attributes & FILE_ATTRIBUTE_DIRECTORY) != 0;
  if (!directory_ready) {
    // Creates every missing parent, so an override pointing at a new path is
    // usable by both the runner and Dart.
    const int created =
        ::SHCreateDirectoryExW(nullptr, data_directory_.c_str(), nullptr);
    if (created != ERROR_SUCCESS && created != ERROR_ALREADY_EXISTS) {
      Fail(L"Cannot create Bot Workspace data directory: " + data_directory_);
      return;
    }
  }

  // The OS resolves path aliases and case for this file, so no second
  // in-process namespace key is needed or wanted.
  const std::wstring lock_path = data_directory_ + L"\\" + kLockFileName;
  HANDLE lock = ::CreateFileW(lock_path.c_str(), GENERIC_WRITE, 0, nullptr,
                              OPEN_ALWAYS, FILE_ATTRIBUTE_HIDDEN, nullptr);
  if (lock == INVALID_HANDLE_VALUE) {
    const DWORD error = ::GetLastError();
    if (error == ERROR_SHARING_VIOLATION) {
      status_ = Status::kAlreadyRunning;
    } else {
      Fail(L"Cannot open Bot Workspace data directory lock: " + lock_path +
           L" (Win32 error " + std::to_wstring(error) + L")");
    }
    return;
  }
  lock_file_ = lock;
  status_ = Status::kFirst;
}

SingleInstance::~SingleInstance() {
  if (lock_file_ != nullptr) {
    ::CloseHandle(lock_file_);
  }
}
