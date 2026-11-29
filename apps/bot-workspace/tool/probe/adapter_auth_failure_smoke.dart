// Synthetic invalid-credential smoke against a released OMP binary.

import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';

import 'package:path/path.dart' as p;

import '../../lib/runtime/omp_credentials.dart';
import '../../lib/runtime/omp_runtime.dart';

const _provider = 'openai';
const _model = 'openai/gpt-4o-mini';
const _prompt = 'Reply with the marker AUTH_FAILURE_SMOKE only.';

Future<void> main(List<String> args) async {
  if (args.length != 1 || !File(args.single).isAbsolute || !File(args.single).existsSync()) {
    stderr.writeln('Usage: dart tool/probe/adapter_auth_failure_smoke.dart '
        '<absolute released omp executable>');
    exitCode = 2;
    return;
  }

  final root = await Directory.systemTemp.createTemp('bot-workspace-auth-failure-');
  final managed = await Directory(p.join(root.path, 'managed-home')).create();
  final work = await Directory(p.join(root.path, 'work')).create();
  final sessions = await Directory(p.join(root.path, 'sessions')).create();
  OmpRuntime? runtime;
  try {
    final random = Random.secure();
    // Clearly synthetic: never a real provider key, never echoed or persisted
    // outside the isolated vault written by OmpCredentials.
    final key = 'qa-synthetic-${base64Url.encode(List<int>.generate(32, (_) => random.nextInt(256)))}';
    final profile = 'auth-failure-${random.nextInt(1 << 32).toRadixString(16)}';

    await OmpCredentials.importApiKey(
      executable: args.single,
      provider: _provider,
      apiKey: key,
      profile: profile,
      managedHome: managed.path,
    );
    final active = await OmpRuntime.start(
      executable: args.single,
      workingDirectory: work.path,
      sessionDirectory: sessions.path,
      model: _model,
      profile: profile,
      managedHome: managed.path,
    );
    runtime = active;

    final terminal = Completer<OmpEvent?>();
    final subscription = active.events.listen((event) {
      if (event.type == 'prompt_result' && !terminal.isCompleted) {
        terminal.complete(event);
      }
    }, onDone: () {
      if (!terminal.isCompleted) {
        terminal.complete(null);
      }
    });

    final ack = await active.prompt(_prompt);
    final ackId = ack['requestId'];
    if (ackId is! String || ackId.isEmpty) {
      throw StateError('No request id in prompt ACK.');
    }
    final event = await terminal.future.timeout(const Duration(seconds: 45));
    await subscription.cancel();
    if (event == null || event.requestId != ackId) {
      throw StateError('Terminal prompt_result is not correlated with the ACK.');
    }

    if (event.data['status'] != 'error') {
      throw StateError('Terminal status is not the expected error.');
    }
    final error = event.data['error'];
    if (error is! Map<String, Object?> || error.length != 1) {
      throw StateError('Terminal error did not expose only sanitized HTTP evidence.');
    }
    final httpStatus = error['httpStatus'];
    if (httpStatus is! int || (httpStatus != 401 && httpStatus != 403)) {
      throw StateError('No provider HTTP 401/403 refusal was observed.');
    }
    if (event.data['agentInvoked'] != true || event.data['sessionSettled'] != true) {
      throw StateError('No terminal evidence for a settled agent turn.');
    }
    final expected = httpStatus == 401
        ? OmpPromptFailure.authentication
        : OmpPromptFailure.provider;
    if (event.promptFailure != expected) {
      throw StateError('Typed prompt failure disagrees with sanitized HTTP evidence.');
    }
    if (!await work.list().isEmpty) {
      throw StateError('Isolated working directory was modified.');
    }
    stdout.writeln('verified request_correlated=true status=error '
        'agent_invoked=true session_settled=true failure=${expected.name} '
        'http_status=$httpStatus work_tree_unchanged=true synthetic_key=true');
  } on Object catch (error) {
    stderr.writeln('Auth failure smoke failed (${error.runtimeType}).');
    exitCode = 1;
  } finally {
    await runtime?.close();
    await root.delete(recursive: true);
  }
}
