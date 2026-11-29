import 'dart:async';

import 'package:flutter/services.dart';

/// Installs the Dart side of the desktop lifecycle channel.
///
/// The native host sends `shutdown` only on an explicit exit; hiding a window
/// is a native concern and must trigger no work here. Flutter initialization
/// is the caller's responsibility. Failures from [shutdown] are surfaced to
/// the caller of the channel method instead of being reported as success.
///
/// Sources: design.md lines 13-16, requirements.md line 41, tasks.md 0F.
Future<void> installDesktopLifecycle({
  required Future<void> Function() shutdown,
}) async {
  const MethodChannel channel =
      MethodChannel('bot_workspace/desktop_lifecycle');

  // At most one teardown runs at a time. Concurrent requests observe its
  // outcome instead of starting a second teardown; the slot is released on
  // both success and failure so a failed exit can be retried.
  Future<void>? inFlight;

  channel.setMethodCallHandler((MethodCall call) async {
    if (call.method != 'shutdown') {
      throw MissingPluginException(
        'Unsupported desktop lifecycle method: ${call.method}',
      );
    }

    final active = inFlight;
    if (active != null) {
      await active;
      return null;
    }

    // Future.sync captures a synchronous throw from [shutdown] as an error
    // future, so every failure is reported through the channel.
    final Future<void> current = Future<void>.sync(shutdown);
    inFlight = current;
    try {
      await current;
      return null;
    } finally {
      if (identical(inFlight, current)) {
        inFlight = null;
      }
    }
  });
}
