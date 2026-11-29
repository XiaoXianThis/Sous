/// Sensitive-free classification of native OMP prompt failures.
///
/// Evidence (installed omp/19.3.0, pinned upstream d90489f6):
/// `packages/coding-agent/src/modes/rpc/rpc-types.ts` `RpcPromptError` (262-272)
/// exposes only `message`, `provider?`, `model?`, `httpStatus?`, `retryable`
/// and `code?` (`'cost_cap'`); `rpc-prompt-results.ts` `promptError` (210-227)
/// never serializes the provider layer's internal auth classification. Provider
/// message text is therefore never inspected: only numeric HTTP 401 is an
/// unambiguous authentication signal (403 can be an egress/request refusal and
/// stays `provider`), alongside the exact `cost_cap` code.
library;

/// Coarse failure class for a native `prompt_result` reported as `error`.
enum OmpPromptFailure { authentication, provider, costCap }

/// Classify a native OMP frame, or return null when it is not an explicit
/// `prompt_result` error. No error text is read or returned.
OmpPromptFailure? classifyOmpPromptFailure(Map<String, Object?> frame) {
  if (frame['type'] != 'prompt_result' || frame['status'] != 'error') {
    return null;
  }
  final error = frame['error'];
  if (error is Map<String, Object?>) {
    if (error['code'] == 'cost_cap') return OmpPromptFailure.costCap;
    final httpStatus = error['httpStatus'];
    if (httpStatus is int && httpStatus == 401) {
      return OmpPromptFailure.authentication;
    }
  }
  return OmpPromptFailure.provider;
}
