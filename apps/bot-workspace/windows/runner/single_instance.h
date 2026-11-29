#ifndef RUNNER_SINGLE_INSTANCE_H_
#define RUNNER_SINGLE_INSTANCE_H_

#include <windows.h>

#include <string>

// Owns the "one instance per data directory" slot for Bot Workspace. The
// directory comes from BOT_WORKSPACE_DATA_DIR when set, otherwise it matches
// path_provider_windows' application support path. Ownership is a lock file in
// that directory, acquired before the Dart engine is created.
class SingleInstance {
 public:
  enum class Status {
    kFirst,
    kAlreadyRunning,
    kError,
  };

  SingleInstance();
  ~SingleInstance();

  SingleInstance(const SingleInstance&) = delete;
  SingleInstance& operator=(const SingleInstance&) = delete;

  Status status() const { return status_; }
  bool is_first() const { return status_ == Status::kFirst; }
  const std::wstring& error() const { return error_; }

 private:
  void Fail(const std::wstring& message);

  std::wstring data_directory_;
  HANDLE lock_file_ = nullptr;
  Status status_ = Status::kError;
  std::wstring error_;
};

#endif  // RUNNER_SINGLE_INSTANCE_H_
