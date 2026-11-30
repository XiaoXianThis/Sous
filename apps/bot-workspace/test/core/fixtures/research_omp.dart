// Test-only scripted RPC child for the research-steering regression.
//
// Compiled with the pinned Dart CLI and launched as the RPC child by
// research_steering_test.dart. This is NOT OMP and proves nothing about native
// runtime acceptance: it only exposes deterministic wire evidence for the
// host's scoped prompt/steer/stop composition. No credentials or real project
// files are read; the session file is created inside the test's session dir.

import 'dart:convert';
import 'dart:io';

Map<String, Object?> _withoutEnvelope(Map<String, Object?> frame) =>
    <String, Object?>{
  for (final entry in frame.entries)
    if (entry.key != 'type' && entry.key != 'id') entry.key: entry.value,
};

List<String> _toolNames(Object? tools) {
  final names = <String>[];
  if (tools is List) {
    for (final tool in tools) {
      if (tool is Map && tool['name'] is String) names.add(tool['name'] as String);
    }
  }
  return names;
}

Future<void> main(List<String> argv) async {
  final work = Directory.current.path;
  final separator = work.endsWith('/') || work.endsWith('\\')
      ? ''
      : Platform.pathSeparator;
  final script = jsonDecode(
        File('$work${separator}research_omp_script.json').readAsStringSync(),
      ) as Map<String, Object?>;
  final records = File('$work${separator}research_omp_record.ndjson')
      .openWrite(mode: FileMode.append);

  void record(String phase, Object? value) {
    records.writeln(jsonEncode(<String, Object?>{'phase': phase, 'value': value}));
  }

  record('argv', argv);

  final sessionFile = script['sessionFile'] as String;
  final session = File(sessionFile);
  if (!session.existsSync()) session.writeAsStringSync('{}\n');

  Map<String, Object?> dataFor(String type, Map<String, Object?> frame) {
    switch (type) {
      case 'negotiate_protocol':
        return <String, Object?>{..._withoutEnvelope(frame), 'protocolVersion': 2};
      case 'get_state':
        return <String, Object?>{
          'sessionFile': sessionFile,
          'sessionId': script['sessionId'] ?? 'research-session-id',
          'model': <String, Object?>{
            'provider': 'fixture',
            'id': 'fixture-model',
            'input': <Object?>['text'],
          },
        };
      case 'set_host_tools':
        return <String, Object?>{'toolNames': _toolNames(frame['tools'])};
      case 'set_subagent_subscription':
        return <String, Object?>{'level': frame['level']};
      case 'get_messages_page':
        return <String, Object?>{'messages': <Object?>[], 'hasMore': false};
      default:
        return <String, Object?>{};
    }
  }

  void write(Map<String, Object?> frame) {
    record('out', frame);
    stdout.writeln(jsonEncode(frame));
  }

  Future<void> flushAll() async {
    await stdout.flush();
    await records.flush();
  }

  final promptIds = <String>[];

  Future<void> handle(Map<String, Object?> frame) async {
    record('in', frame);
    final type = frame['type'];
    final id = frame['id'];
    // Optional deterministic ordering: ship an earlier, separate settlement
    // before the steer command's ACK (and before the host admits that steer).
    if (type == 'prompt' &&
        frame['streamingBehavior'] == 'steer' &&
        script['earlySettlementBeforeSteerAck'] == true) {
      write(<String, Object?>{
        'type': 'session_settled',
        'sessionFile': sessionFile,
        'sessionId': script['sessionId'] ?? 'research-session-id',
      });
      await flushAll();
      await Future<void>.delayed(const Duration(milliseconds: 25));
    }
    if (id is String) {
      write(<String, Object?>{
        'type': 'response',
        'id': id,
        'success': true,
        'command': type,
        'data': dataFor('$type', frame),
      });
    } else if (type == 'negotiate_protocol') {
      write(<String, Object?>{
        'type': 'negotiate_protocol',
        'protocolVersion': 2,
        'supportedProtocolVersions': <Object?>[2],
      });
    }

    if (type == 'prompt' && id is String) {
      promptIds.add(id);
      final message = frame['message'];
      if (message is String) {
        // The host only accepts a stop for a user utterance that this runtime
        // actually consumed. Replay the submitted envelope verbatim so the
        // `[workspace-input:<id>]` prefix identifies the exact linked input.
        write(<String, Object?>{
          'type': 'message_start',
          'messageId': 'consumed-$id',
          'message': <String, Object?>{'role': 'user', 'content': message},
        });
      }
    }

    // Test-only hooks through a scoped command: no prompt_result is emitted on
    // ACK. The terminal shape is driven only when the test asks for it.
    // emulateAbort: original completed, last (steer) aborted + settled.
    // emulateStandaloneAbort: original aborted (steer may be aborted too).
    // emulateCompletedOnly: every prompt completed + settled.
    final aborted = frame['emulateAbort'] == true;
    final standaloneAbort = frame['emulateStandaloneAbort'] == true;
    final completedOnly = frame['emulateCompletedOnly'] == true;
    if (aborted || standaloneAbort || completedOnly) {
      for (var index = 0; index < promptIds.length; index++) {
        final last = index == promptIds.length - 1;
        write(<String, Object?>{
          'type': 'prompt_result',
          'id': promptIds[index],
          'status': standaloneAbort || (aborted && last) ? 'aborted' : 'completed',
          if (last) 'sessionSettled': true,
        });
      }
    }
    // Two-phase hooks: settlement and aborted results are separate frames, so
    // the host cannot treat an ACK or aborted result alone as a stopped run.
    if (frame['emitSettled'] == true ||
        frame['emitSettledThenAborted'] == true) {
      write(<String, Object?>{
        'type': 'session_settled',
        'sessionFile': sessionFile,
        'sessionId': script['sessionId'] ?? 'research-session-id',
      });
    }
    if (frame['emitAbortedResults'] == true ||
        frame['emitSettledThenAborted'] == true ||
        frame['emitCompletedResults'] == true) {
      for (final id in promptIds) {
        write(<String, Object?>{
          'type': 'prompt_result',
          'id': id,
          'status': frame['emitCompletedResults'] == true
              ? 'completed'
              : 'aborted',
        });
      }
    }
    await flushAll();
  }

  write(<String, Object?>{
    'type': 'ready',
    'protocolVersion': 1,
    'supportedProtocolVersions': <Object?>[1, 2],
  });
  await flushAll();

  await for (final line
      in stdin.transform(utf8.decoder).transform(const LineSplitter())) {
    if (line.trim().isEmpty) continue;
    Object? decoded;
    try {
      decoded = jsonDecode(line);
    } catch (_) {
      continue;
    }
    if (decoded is! Map) continue;
    await handle(Map<String, Object?>.from(decoded));
  }
  await flushAll();
}
