import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:path/path.dart' as p;

import 'omp_environment.dart';

/// Local, non-secret failure from credential provisioning.
///
/// Child diagnostics, the API key, environment values, filesystem paths and
/// the JSON payload are never copied into [message], so instances are safe to
/// log or show in the UI.
class OmpCredentialsException implements Exception {
  const OmpCredentialsException(this.code, this.message);

  /// Stable machine-readable reason: `invalid_profile`, `invalid_provider`,
  /// `invalid_api_key`, `invalid_executable`, `invalid_managed_home`,
  /// `workspace_failed`, `start_timeout`, `start_failed`, `stdin_timeout`,
  /// `stdin_failed`, `wait_failed`, `timeout`, `import_failed`.
  final String code;

  /// Safe description built from local state only.
  final String message;

  @override
  String toString() => 'OmpCredentialsException($code): $message';
}

/// GUI-time provisioning of one API key into a **dedicated OMP profile**.
///
/// Uses the upstream `omp auth import -` document format, verified against
/// `packages/coding-agent/src/commands/auth.ts:33-46` (version `1`,
/// `credentials[].provider`, `credentials[].credential` of type `api_key` with
/// a non-empty `key`) at pinned commit `cd6154cc`. The key is written only to
/// the child's stdin; it never appears in argv, environment, thrown messages or
/// captured output.
final class OmpCredentials {
  const OmpCredentials._();

  static const Duration _startTimeout = Duration(seconds: 10);
  static const Duration _stdinTimeout = Duration(seconds: 10);
  static const Duration _exitTimeout = Duration(seconds: 30);

  static const List<String> _reservedDevices = <String>['con', 'prn', 'aux', 'nul'];

  /// Import [apiKey] for [provider] into the dedicated [profile] vault.
  ///
  /// [executable] must be an absolute path to the fixed OMP binary. The child
  /// is started without a shell, from a fresh temporary directory (so a
  /// project `.env` cannot be discovered), and with only
  /// [ompProcessEnvironment] entries. When [managedHome] is supplied, the
  /// helper redirects the child's home variables to that existing directory.
  /// No profile directory is read here.
  ///
  /// `--profile=<name>` is placed **before** `auth`: OMP's bootstrap preparser
  /// (`packages/coding-agent/src/cli/profile-bootstrap.ts:71-93`) stops global
  /// flag extraction at the first registered subcommand, and `auth` is not a
  /// launch-shaped command (`cli-commands.ts:335`). A trailing
  /// `--profile=...` is rejected by `auth` as an unknown option.
  static Future<void> importApiKey({
    required String executable,
    required String provider,
    required String apiKey,
    required String profile,
    String? managedHome,
  }) async {
    final Map<String, String> environment;
    try {
      environment = ompProcessEnvironment(managedHome: managedHome);
    } on Object catch (_) {
      throw const OmpCredentialsException(
        'invalid_managed_home',
        'managed home must be an existing absolute directory',
      );
    }
    final profileName = _validProfile(profile);
    final providerId = _required(provider, 'invalid_provider');
    final key = _required(apiKey, 'invalid_api_key');
    if (!p.isAbsolute(executable)) {
      throw const OmpCredentialsException(
        'invalid_executable',
        'executable must be an absolute path',
      );
    }

    final payload = jsonEncode(<String, Object>{
      'version': 1,
      'credentials': <Object>[
        <String, Object>{
          'provider': providerId,
          'credential': <String, Object>{'type': 'api_key', 'key': key},
        },
      ],
    });

    Directory workDir;
    try {
      workDir = await Directory.systemTemp.createTemp('omp-cred-');
    } on Object catch (_) {
      throw const OmpCredentialsException(
        'workspace_failed',
        'could not prepare temporary working directory',
      );
    }

    final Future<Process> starting;
    try {
      starting = Process.start(
        executable,
        <String>['--profile=$profileName', 'auth', 'import', '-'],
        environment: environment,
        includeParentEnvironment: false,
        runInShell: false,
        workingDirectory: workDir.path,
      );
    } on Object catch (_) {
      await _remove(workDir);
      throw const OmpCredentialsException('start_failed', 'could not start OMP');
    }

    final Process process;
    try {
      process = await starting.timeout(
        _startTimeout,
        onTimeout: () => throw const OmpCredentialsException(
          'start_timeout',
          'OMP did not start in time',
        ),
      );
    } on OmpCredentialsException {
      // The start future may still resolve later; kill that late child so it
      // is never left running without an owner.
      starting.then(
        (Process late) => _kill(late),
        onError: (Object _) {},
      );
      await _remove(workDir);
      rethrow;
    } on Object catch (_) {
      await _remove(workDir);
      throw const OmpCredentialsException('start_failed', 'could not start OMP');
    }

    StreamSubscription<List<int>>? stdoutSub;
    StreamSubscription<List<int>>? stderrSub;
    var exitObserved = false;
    try {
      // Drain eagerly so a chatty child cannot block on a full pipe. Bytes are
      // dropped immediately; nothing is buffered, decoded or rethrown.
      stdoutSub = process.stdout.listen((_) {}, onError: (Object _) {});
      stderrSub = process.stderr.listen((_) {}, onError: (Object _) {});

      // A stalled stdin must not bypass the overall deadline.
      try {
        await () async {
          process.stdin.add(utf8.encode('$payload\n'));
          await process.stdin.flush();
          await process.stdin.close();
        }().timeout(
          _stdinTimeout,
          onTimeout: () => throw const OmpCredentialsException(
            'stdin_timeout',
            'could not deliver credential payload in time',
          ),
        );
      } on OmpCredentialsException {
        rethrow;
      } on Object catch (_) {
        throw const OmpCredentialsException(
          'stdin_failed',
          'could not deliver credential payload',
        );
      }

      var timedOut = false;
      final int code;
      try {
        code = await process.exitCode.timeout(
          _exitTimeout,
          onTimeout: () {
            timedOut = true;
            _kill(process);
            return -1;
          },
        );
      } on Object catch (_) {
        throw const OmpCredentialsException(
          'wait_failed',
          'could not observe OMP exit',
        );
      }
      if (timedOut) {
        throw const OmpCredentialsException(
          'timeout',
          'OMP did not finish in time',
        );
      }
      exitObserved = true;
      if (code != 0) {
        throw OmpCredentialsException(
          'import_failed',
          'OMP exited with status $code',
        );
      }
    } finally {
      // Only kill when no exit was observed; a finished child is left alone.
      if (!exitObserved) {
        _kill(process);
      }
      await _cancel(stdoutSub);
      await _cancel(stderrSub);
      await _remove(workDir);
    }
  }

  /// Upstream name rules (dirs.ts:64-82), plus rejection of the implicit
  /// `default` profile: provisioning must never touch the global user vault.
  /// Implemented with explicit prefix/range checks instead of RegExp.
  static String _validProfile(String value) {
    final name = value.trim();
    if (name.isEmpty || name == 'default') {
      throw const OmpCredentialsException(
        'invalid_profile',
        'a dedicated OMP profile is required',
      );
    }
    if (name == '.' ||
        name == '..' ||
        name.endsWith('.') ||
        !_validName(name) ||
        _isReservedDevice(name)) {
      throw const OmpCredentialsException(
        'invalid_profile',
        'profile name is not a valid OMP profile',
      );
    }
    return name;
  }

  /// Equivalent of upstream `^[a-z0-9][a-z0-9._-]{0,63}$`.
  static bool _validName(String name) {
    if (name.isEmpty || name.length > 64 || !_lowerAlphaNum(name.codeUnitAt(0))) {
      return false;
    }
    for (var i = 1; i < name.length; i++) {
      final c = name.codeUnitAt(i);
      if (!_lowerAlphaNum(c) && c != 0x2E && c != 0x5F && c != 0x2D) {
        return false;
      }
    }
    return true;
  }

  static bool _lowerAlphaNum(int c) =>
      (c >= 0x61 && c <= 0x7A) || (c >= 0x30 && c <= 0x39);

  /// Windows reserved device basenames, with any extension (dirs.ts:49-53).
  static bool _isReservedDevice(String name) {
    final dot = name.indexOf('.');
    final base = (dot < 0 ? name : name.substring(0, dot)).toLowerCase();
    if (_reservedDevices.contains(base)) return true;
    if (base.length == 4 && (base.startsWith('com') || base.startsWith('lpt'))) {
      final digit = base.codeUnitAt(3);
      return digit >= 0x30 && digit <= 0x39;
    }
    return false;
  }

  static String _required(String value, String code) {
    if (value.trim().isEmpty) {
      throw OmpCredentialsException(code, 'value must not be empty');
    }
    return value;
  }

  static void _kill(Process process) {
    try {
      process.kill();
    } on Object catch (_) {
      // Already exited or unreachable; cleanup is best-effort and silent.
    }
  }

  static Future<void> _cancel(StreamSubscription<List<int>>? subscription) async {
    if (subscription == null) return;
    try {
      await subscription.cancel();
    } on Object catch (_) {
      // Stream already closed.
    }
  }

  /// Best-effort temp cleanup; never surface a filesystem path in an error.
  static Future<void> _remove(Directory directory) async {
    try {
      await directory.delete(recursive: true);
    } on Object catch (_) {
      // Locked or already gone; the credential import outcome stands.
    }
  }
}
