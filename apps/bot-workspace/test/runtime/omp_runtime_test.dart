// Focused adapter contract regressions. The child is a compiled test fixture,
// not OMP: these tests prove adapter behavior only, never native acceptance.
// No credentials, real projects or customer data are used.

import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

/// Locate the Dart CLI that matches the SDK under test. Under `dart test`
/// [Platform.resolvedExecutable] is that CLI; under `flutter test` it is the
/// engine tester, so walk up to Flutter's `bin/cache/dart-sdk`.
String _findDartCli() {
  final executableName = Platform.isWindows ? 'dart.exe' : 'dart';
  final resolved = Platform.resolvedExecutable;
  if (p.basename(resolved) == executableName) return resolved;
  var directory = p.dirname(resolved);
  for (var depth = 0; depth < 10; depth++) {
    final candidates = <String>[
      p.join(directory, 'bin', 'cache', 'dart-sdk', 'bin', executableName),
      p.join(directory, 'dart-sdk', 'bin', executableName),
    ];
    for (final candidate in candidates) {
      if (File(candidate).existsSync()) return candidate;
    }
    final parent = p.dirname(directory);
    if (parent == directory) break;
    directory = parent;
  }
  return 'dart';
}

void main() {
  late Directory toolDirectory;
  late String fixtureExecutable;
  late Directory caseDirectory;
  late String workDirectory;
  late String sessionDirectory;
  late String scriptPath;
  late String recordPath;
  OmpRuntime? runtime;

  setUpAll(() async {
    toolDirectory = await Directory.systemTemp.createTemp('wok-fixture-');
    fixtureExecutable = p.join(
      toolDirectory.path,
      Platform.isWindows ? 'fake_omp.exe' : 'fake_omp',
    );
    final source = p.join(
      Directory.current.path,
      'test',
      'runtime',
      'fake_omp.dart',
    );
    if (!File(source).existsSync()) {
      fail('Cannot locate fake OMP fixture at $source (cwd ${Directory.current.path}).');
    }
    final result = await Process.run(_findDartCli(), <String>[
      'compile', 'exe', '-o', fixtureExecutable, source,
    ]);
    if (result.exitCode != 0) {
      fail('Could not compile fake OMP fixture: ${result.stderr}');
    }
  });

  tearDownAll(() async {
    try {
      await toolDirectory.delete(recursive: true);
    } catch (_) {
      // A still-open child on Windows may hold the file briefly; temp only.
    }
  });

  setUp(() async {
    caseDirectory = await Directory.systemTemp.createTemp('wok-runtime-case-');
    workDirectory =
        (await Directory(p.join(caseDirectory.path, 'work')).create()).path;
    sessionDirectory =
        (await Directory(p.join(caseDirectory.path, 'sessions')).create()).path;
    scriptPath = p.join(workDirectory, 'fake_omp_script.json');
    recordPath = p.join(workDirectory, 'fake_omp_record.ndjson');
    runtime = null;
  });

  tearDown(() async {
    await runtime?.close();
    runtime = null;
    try {
      await caseDirectory.delete(recursive: true);
    } catch (_) {
      // Best effort: all children are closed before the directory is removed.
    }
  });

  Future<OmpRuntime> startFixture({
    Map<String, Object?> script = const <String, Object?>{},
    List<OmpBusinessTool> businessTools = const <OmpBusinessTool>[],
    String? sessionId,
    String? workingDirectory,
    String? profile,
    String? managedHome,
    String? configOverlay,
    List<String> tools = const <String>[],
  }) async {
    // The child resolves its script and record from its own cwd, which may be
    // the managed home's project directory rather than the default work dir.
    final actualWork = workingDirectory ?? workDirectory;
    scriptPath = p.join(actualWork, 'fake_omp_script.json');
    recordPath = p.join(actualWork, 'fake_omp_record.ndjson');
    await File(scriptPath).writeAsString(jsonEncode(script));
    final active = await OmpRuntime.start(
      executable: fixtureExecutable,
      workingDirectory: actualWork,
      sessionDirectory: sessionDirectory,
      sessionId: sessionId,
      tools: tools,
      businessTools: businessTools,
      profile: profile,
      managedHome: managedHome,
      configOverlay: configOverlay,
    );
    runtime = active;
    return active;
  }

  List<Map<String, Object?>> _records() {
    final file = File(recordPath);
    if (!file.existsSync()) return <Map<String, Object?>>[];
    return file
        .readAsLinesSync()
        .where((line) => line.trim().isNotEmpty)
        .map((line) => jsonDecode(line) as Map<String, Object?>)
        .toList();
  }

  List<Map<String, Object?>> _inbound() => _records()
      .where((record) => record['phase'] == 'in')
      .map((record) => record['value'] as Map<String, Object?>)
      .toList();

  List<Object?> _argv() {
    final entry = _records().firstWhere((record) => record['phase'] == 'argv');
    return (entry['value'] as List).cast<Object?>();
  }

  Map<String, Object?> _childEnvironment() {
    final entry = _records().firstWhere((record) => record['phase'] == 'env');
    return entry['value'] as Map<String, Object?>;
  }

  Future<void> waitForInbound(int count, String type) async {
    final deadline = DateTime.now().add(const Duration(seconds: 5));
    while (DateTime.now().isBefore(deadline)) {
      if (_inbound().where((frame) => frame['type'] == type).length >= count) {
        return;
      }
      await Future<void>.delayed(const Duration(milliseconds: 10));
    }
    fail('Timed out waiting for $count inbound "$type" frames.');
  }

  Future<void> expectRejected(
    Future<OmpRuntime> Function() start,
    String fragment,
  ) async {
    await expectLater(
      start(),
      throwsA(
        isA<ArgumentError>().having(
          (error) => '$error',
          'message',
          contains(fragment),
        ),
      ),
    );
  }

  Future<OmpEvent> waitForMarker(Stream<OmpEvent> events, String tag) =>
      events
          .where(
            (event) =>
                event.type == 'contract_marker' && event.data['tag'] == tag,
          )
          .first
          .timeout(const Duration(seconds: 5));

  test('start rejects every relative path before spawning a child', () async {
    final absolute = p.join(caseDirectory.path, 'unused');
    await expectRejected(
      () => OmpRuntime.start(
        executable: 'relative/omp',
        workingDirectory: workDirectory,
        sessionDirectory: sessionDirectory,
      ),
      'absolute',
    );
    await expectRejected(
      () => OmpRuntime.start(
        executable: absolute,
        workingDirectory: 'relative/work',
        sessionDirectory: sessionDirectory,
      ),
      'absolute',
    );
    await expectRejected(
      () => OmpRuntime.start(
        executable: absolute,
        workingDirectory: workDirectory,
        sessionDirectory: 'relative/sessions',
      ),
      'absolute',
    );
    await expectRejected(
      () => OmpRuntime.start(
        executable: absolute,
        workingDirectory: workDirectory,
        sessionDirectory: sessionDirectory,
        sessionId: 'relative/session.json',
      ),
      'absolute',
    );
  });

  test('resume outside the scoped session directory is rejected before spawn',
      () async {
    final outside = File(p.join(caseDirectory.path, 'outside.json'));
    await outside.writeAsString('{}\n');
    await expectRejected(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: workDirectory,
        sessionDirectory: sessionDirectory,
        sessionId: outside.path,
      ),
      'outside its session directory',
    );
  });

  test('child gets absolute scoped arguments and adapter exposes negotiated state',
      () async {
    final active = await startFixture();
    final argv = _argv();
    expect(argv, contains('--mode=rpc-ui'));
    expect(argv, contains('--no-tools'));
    expect(argv, contains('--no-skills'));
    expect(argv, contains('--no-rules'));
    expect(argv, contains('--no-context-files'));
    final resolved = await Directory(sessionDirectory).resolveSymbolicLinks();
    expect(argv, contains('--session-dir=$resolved'));
    expect(
      argv.any((argument) => '$argument'.contains('--restore')),
      isFalse,
      reason: 'resume must not restart work',
    );
    expect(
      argv.any((argument) => '$argument'.contains('approval-mode')),
      isFalse,
      reason: 'the product must not override the native approval mode',
    );
    expect(_inbound().map((frame) => frame['type']), contains('negotiate_protocol'));

    expect(active.sessionIdentity, 'fixture-session-id');
    expect(active.sessionFile, isNotNull);
    expect(p.isWithin(sessionDirectory, active.sessionFile!), isTrue);
    expect(active.capabilities.hostTools, isTrue);
    expect(active.capabilities.subagents, isTrue);
    expect(active.capabilities.messagePages, isTrue);
    expect(active.capabilities.imageInput, isTrue);
  });

  test('in-scope resume reopens the exact session file without restore', () async {
    final resume = File(p.join(sessionDirectory, 'resume.json'));
    await resume.writeAsString('{}\n');
    final active = await startFixture(sessionId: resume.path);
    expect(active.sessionFile, await resume.resolveSymbolicLinks());
    expect(
      _argv().any(
        (argument) => '$argument'.startsWith('--resume='),
      ),
      isTrue,
    );
    expect(
      _argv().any((argument) => '$argument'.contains('--restore')),
      isFalse,
    );
  });

  test('successful prompt ACK exposes a request id shared by its correlated events',
      () async {
    final active = await startFixture(
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'prompt': <Object?>[
            <String, Object?>{
              'type': 'prompt_result',
              'id': '@id',
              'status': 'completed',
            },
            <String, Object?>{
              'type': 'message_end',
              'messageId': 'm-ack',
              'data': <String, Object?>{
                'message': <String, Object?>{'role': 'assistant'},
              },
            },
          ],
        },
      },
    );
    final events = <OmpEvent>[];
    final subscription = active.events.listen(events.add);
    final terminal = active.events
        .where((event) => event.type == 'prompt_result')
        .first
        .timeout(const Duration(seconds: 5));
    final messageEndFuture = active.events
        .where(
          (event) => event.type == 'message_end' && event.messageId == 'm-ack',
        )
        .first
        .timeout(const Duration(seconds: 5));
    const promptText = 'ordinary prompt for correlation';
    final ack = await active.prompt(promptText);
    final completed = await terminal;
    await subscription.cancel();

    expect(ack['requestId'], isA<String>());
    expect(ack['requestId'], startsWith('req_'));
    expect(completed.requestId, ack['requestId']);
    expect(completed.data['status'], 'completed');
    final ended = await messageEndFuture;
    expect(ended.messageId, 'm-ack');
    final responses = events
        .where(
          (event) =>
              event.type == 'response' && event.data['id'] == ack['requestId'],
        )
        .toList();
    expect(responses, hasLength(1));
    expect(responses.single.requestId, ack['requestId']);
    final prompts = _inbound().where((frame) => frame['type'] == 'prompt').toList();
    expect(prompts, hasLength(1));
    expect(prompts.single['message'], promptText,
        reason: 'ordinary chat text is sent verbatim');
  });

  test('correlated prompt failure exposes only safe structured evidence', () async {
    final active = await startFixture(script: {
      'onCommand': {
        'prompt': [
          {
            'type': 'prompt_result', 'id': '@id', 'status': 'error',
            'sessionSettled': true,
            'error': {
              'httpStatus': 401,
              'message': 'synthetic private provider diagnostic',
              'code': 'unrecognized_provider_code',
              'provider': 'untrusted provider fields',
            },
          },
        ],
      },
    });
    final terminal = active.events.firstWhere((event) => event.type == 'prompt_result');
    final ack = await active.prompt('synthetic correlated request');
    final failure = await terminal.timeout(const Duration(seconds: 5));
    expect(ack['requestId'], isA<String>());
    expect(failure.requestId, ack['requestId']);
    expect(failure.promptFailure, OmpPromptFailure.authentication);
    expect(failure.data['error'], {'httpStatus': 401});
  });

  test('events keep wire order with consecutive local sequence numbers', () async {
    final active = await startFixture(
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'get_messages': <Object?>[
            <String, Object?>{'type': 'delta', 'data': <String, Object?>{'text': 'a'}},
            <String, Object?>{
              'type': 'message_end',
              'data': <String, Object?>{'message': <String, Object?>{'role': 'assistant'}},
            },
            <String, Object?>{
              'type': 'tool_execution_end',
              'data': <String, Object?>{'toolName': 'contract_tool'},
            },
            <String, Object?>{'type': 'contract_marker', 'tag': 'order'},
          ],
        },
      },
    );
    final events = <OmpEvent>[];
    final done = Completer<void>();
    final subscription = active.events.listen((event) {
      events.add(event);
      if (event.type == 'contract_marker' && event.data['tag'] == 'order') {
        if (!done.isCompleted) done.complete();
      }
    });
    await active.command('get_messages');
    await done.future.timeout(const Duration(seconds: 5));
    await subscription.cancel();

    expect(
      events.map((event) => event.type).toList(),
      <String>[
        'response',
        'delta',
        'message_end',
        'tool_execution_end',
        'contract_marker',
      ],
    );
    for (var index = 1; index < events.length; index++) {
      expect(events[index].sequence, events[index - 1].sequence + 1);
    }
  });

  test('host_tool_call dispatches once per frame id and correlates toolCallId',
      () async {
    final calls = <Map<String, Object?>>[];
    final done = Completer<void>();
    final active = await startFixture(
      businessTools: <OmpBusinessTool>[
        OmpBusinessTool(
          name: 'contract_tool',
          description: 'Return a fixed marker for adapter regression only.',
          parameters: const <String, Object?>{
            'type': 'object',
            'properties': <String, Object?>{
              'marker': <String, Object?>{'type': 'string'},
            },
            'required': <Object?>['marker'],
            'additionalProperties': false,
          },
          executeWithId: (arguments, toolCallId) {
            calls.add(<String, Object?>{
              'marker': arguments['marker'],
              'toolCallId': toolCallId,
            });
            if (calls.length == 2 && !done.isCompleted) done.complete();
            return <String, Object?>{'seen': arguments['marker']};
          },
        ),
      ],
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'get_messages': <Object?>[
            <String, Object?>{
              'type': 'host_tool_call',
              'id': 'ht-1',
              'toolName': 'contract_tool',
              'toolCallId': 'call-A',
              'arguments': <String, Object?>{'marker': 'A'},
            },
            <String, Object?>{
              'type': 'host_tool_call',
              'id': 'ht-1',
              'toolName': 'contract_tool',
              'toolCallId': 'call-B',
              'arguments': <String, Object?>{'marker': 'B'},
            },
            <String, Object?>{
              'type': 'host_tool_call',
              'id': 'ht-2',
              'toolName': 'contract_tool',
              'toolCallId': 'call-C',
              'arguments': <String, Object?>{'marker': 'C'},
            },
            <String, Object?>{'type': 'contract_marker', 'tag': 'tools'},
          ],
        },
      },
    );
    final marker = waitForMarker(active.events, 'tools');
    await active.command('get_messages');
    await marker;
    await done.future.timeout(const Duration(seconds: 5));
    await waitForInbound(2, 'host_tool_result');

    expect(calls, hasLength(2));
    expect(calls[0]['toolCallId'], 'call-A');
    expect(calls[1]['toolCallId'], 'call-C');
    final results = _inbound()
        .where((frame) => frame['type'] == 'host_tool_result')
        .toList();
    expect(results, hasLength(2));
    expect(results.map((result) => result['id']), containsAll(<Object?>['ht-1', 'ht-2']));
    for (final result in results) {
      expect(result['isError'], false);
      final content = ((result['result'] as Map)['content'] as List).single as Map;
      expect(content['type'], 'text');
      expect(jsonDecode(content['text'] as String), isA<Map>());
    }
  });

  test('host_tool_cancel prevents a late result for that frame id', () async {
    final gate = Completer<Map<String, Object?>>();
    final called = Completer<String>();
    final active = await startFixture(
      businessTools: <OmpBusinessTool>[
        OmpBusinessTool(
          name: 'contract_tool',
          description: 'Block until the test releases the result.',
          parameters: const <String, Object?>{
            'type': 'object',
            'properties': <String, Object?>{},
          },
          executeWithId: (arguments, toolCallId) {
            if (!called.isCompleted) called.complete(toolCallId);
            return gate.future;
          },
        ),
      ],
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'get_messages': <Object?>[
            <String, Object?>{
              'type': 'host_tool_call',
              'id': 'ht-cancel',
              'toolName': 'contract_tool',
              'toolCallId': 'call-cancel',
              'arguments': <String, Object?>{},
            },
            <String, Object?>{
              'type': 'host_tool_cancel',
              'targetId': 'ht-cancel',
            },
            <String, Object?>{'type': 'contract_marker', 'tag': 'cancelled'},
          ],
        },
      },
    );
    final marker = waitForMarker(active.events, 'cancelled');
    await active.command('get_messages');
    await marker;
    expect(await called.future.timeout(const Duration(seconds: 5)), 'call-cancel');
    gate.complete(<String, Object?>{'late': true});
    await Future<void>.delayed(const Duration(milliseconds: 100));

    expect(
      _inbound().where(
        (frame) =>
            frame['type'] == 'host_tool_result' && frame['id'] == 'ht-cancel',
      ),
      isEmpty,
    );
  });

  test('native approval confirm and cancel apply only to a pending request',
      () async {
    final active = await startFixture(
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'get_messages': <Object?>[
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-1',
              'method': 'confirm',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-2',
              'method': 'confirm',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-3',
              'method': 'input',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-4',
              'method': 'confirm',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'cancel-4',
              'method': 'cancel',
              'targetId': 'ap-4',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-5',
              'method': 'confirm',
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-select',
              'method': 'select',
              'options': <Object?>['Approve', 'Deny'],
            },
            <String, Object?>{
              'type': 'extension_ui_request',
              'id': 'ap-select-2',
              'method': 'select',
              'options': <Object?>['Approve', 'Deny'],
            },
            <String, Object?>{'type': 'contract_marker', 'tag': 'approvals'},
          ],
        },
      },
    );
    final marker = waitForMarker(active.events, 'approvals');
    await active.command('get_messages');
    await marker;

    await active.respondApproval('ap-1', true);
    await expectLater(
      active.respondApproval('ap-1', true),
      throwsA(isA<StateError>()),
    );
    await active.respondApproval('ap-2', null);
    await active.respondApproval('ap-3', 'yes');
    await expectLater(
      active.respondApproval('ap-4', true),
      throwsA(isA<StateError>()),
    );
    await expectLater(
      active.respondApproval('missing', true),
      throwsA(isA<StateError>()),
    );
    await expectLater(
      active.respondApproval('ap-5', 'not-a-bool'),
      throwsA(isA<ArgumentError>()),
    );
    await active.respondApproval('ap-5', false);
    await expectLater(
      active.respondApproval('ap-select', true),
      throwsA(isA<ArgumentError>()),
    );
    await expectLater(
      active.respondApproval('ap-select', 7),
      throwsA(isA<ArgumentError>()),
    );
    await expectLater(
      active.respondApproval('ap-select', 'Maybe'),
      throwsA(isA<ArgumentError>()),
    );
    await active.respondApproval('ap-select', 'Approve');
    await active.respondApproval('ap-select-2', 'Deny');

    await waitForInbound(6, 'extension_ui_response');
    final responses = _inbound()
        .where((frame) => frame['type'] == 'extension_ui_response')
        .toList();
    final byId = <Object?, Map<String, Object?>>{
      for (final response in responses) response['id']: response,
    };
    expect(byId.keys, containsAll(<Object?>[
      'ap-1', 'ap-2', 'ap-3', 'ap-5', 'ap-select', 'ap-select-2',
    ]));
    expect(byId['ap-1']!['confirmed'], true);
    expect(byId['ap-1']!.containsKey('cancelled'), isFalse);
    expect(byId['ap-2']!['cancelled'], true);
    expect(byId['ap-2']!.containsKey('confirmed'), isFalse);
    expect(byId['ap-3']!['value'], 'yes');
    expect(byId['ap-5']!['confirmed'], false);
    expect(byId.containsKey('ap-4'), isFalse);
    expect(byId['ap-select']!['value'], 'Approve');
    expect(byId['ap-select']!.containsKey('confirmed'), isFalse);
    expect(byId['ap-select']!.containsKey('cancelled'), isFalse);
    expect(byId['ap-select-2']!['value'], 'Deny');
  });

  test('lost child response reports unknown delivery and close is not retryable',
      () async {
    final active = await startFixture(
      script: <String, Object?>{'exitOn': 'prompt'},
    );
    await expectLater(
      active.prompt('no reply'),
      throwsA(
        isA<OmpRpcException>()
            .having(
              (error) => error.delivery,
              'delivery',
              OmpRpcDelivery.unknown,
            )
            .having(
              (error) => error.code,
              'code',
              isIn(<Object?>['stream_closed', 'process_exit']),
            ),
      ),
    );
    await active.close();
    expect(active.isClosed, isTrue);
    await expectLater(
      active.command('get_state'),
      throwsA(
        isA<OmpRpcException>().having(
          (error) => error.delivery,
          'delivery',
          OmpRpcDelivery.definitelyNotSent,
        ),
      ),
    );
    expect(
      _inbound().where((frame) => frame['type'] == 'prompt'),
      hasLength(1),
      reason: 'a lost ACK must not be replayed automatically',
    );
  });

  test('closed stdout leaves a written command in unknown delivery', () async {
    final active = await startFixture(
      script: <String, Object?>{'closeStdoutOn': 'prompt'},
    );
    await expectLater(
      active.prompt('no reply, just a closed pipe'),
      throwsA(
        isA<OmpRpcException>()
            .having(
              (error) => error.delivery,
              'delivery',
              OmpRpcDelivery.unknown,
            )
            .having((error) => error.code, 'code', 'stream_closed'),
      ),
    );
    await active.close();
    expect(
      _inbound().where((frame) => frame['type'] == 'prompt'),
      hasLength(1),
      reason: 'the frame was handed to stdin exactly once',
    );
  });

  test('v2 outgoing frame above one MiB is chunked and reassembled by the child',
      () async {
    final active = await startFixture(
      script: <String, Object?>{
        'onCommand': <String, Object?>{
          'prompt': <Object?>[
            <String, Object?>{'type': 'contract_marker', 'tag': 'large-out'},
          ],
        },
      },
    );
    final marker = waitForMarker(active.events, 'large-out');
    final hugeMessage = 'payload ${'x' * (1200 * 1024)}';
    final ack = await active.prompt(hugeMessage);
    await marker;

    expect(ack['requestId'], isA<String>());
    final prompts =
        _inbound().where((frame) => frame['type'] == 'prompt').toList();
    expect(prompts, hasLength(1));
    expect(prompts.single['message'], hugeMessage);
    final chunks =
        _records().where((record) => record['phase'] == 'chunk').toList();
    expect(chunks.length, greaterThan(1),
        reason: 'a frame above one MiB must travel as v2 chunks');
    expect(
      (chunks.first['value'] as Map<String, Object?>)['type'],
      'rpc_chunk',
    );
  });

  test('v2 incoming frame above one MiB becomes one ordered adapter event',
      () async {
    final active = await startFixture(
      script: <String, Object?>{
        'chunkOn': <String, Object?>{'get_messages': 'incoming-large'},
        'onCommand': <String, Object?>{
          'get_messages': <Object?>[
            <String, Object?>{'type': 'contract_marker', 'tag': 'large-in'},
          ],
        },
      },
    );
    final events = <OmpEvent>[];
    final done = Completer<void>();
    final subscription = active.events.listen((event) {
      events.add(event);
      if (event.type == 'contract_marker' && event.data['tag'] == 'large-in') {
        if (!done.isCompleted) done.complete();
      }
    });
    await active.command('get_messages');
    await done.future.timeout(const Duration(seconds: 10));
    await subscription.cancel();

    final large =
        events.where((event) => event.type == 'contract_large').toList();
    expect(large, hasLength(1));
    expect(large.single.data['marker'], 'incoming-large');
    expect((large.single.data['blob'] as String).length, 1200 * 1024);
    final marker = events.firstWhere((event) => event.type == 'contract_marker');
    expect(marker.sequence, greaterThan(large.single.sequence));
  });

  test('leading slash commands are denied before any frame is written', () async {
    final active = await startFixture();
    Future<void> deny(Future<Object?> Function() action) => expectLater(
          action(),
          throwsA(
            isA<OmpRpcException>()
                .having((error) => error.code, 'code', 'native_command_disabled')
                .having((error) => error.type, 'type', 'prompt')
                .having(
                  (error) => error.delivery,
                  'delivery',
                  OmpRpcDelivery.definitelyNotSent,
                ),
          ),
        );
    await deny(() => active.prompt('/status'));
    await deny(() => active.prompt('   /approve marker'));
    await deny(() => active.command('abort_and_prompt', <String, Object?>{
      'message': '/steer now',
    }));
    expect(
      _inbound().where(
        (frame) =>
            frame['type'] == 'prompt' || frame['type'] == 'abort_and_prompt',
      ),
      isEmpty,
      reason: 'a disabled native command must not reach the child stdin',
    );
  });

  test('managed home rejects missing, blank and default profiles', () async {
    final home =
        await Directory(p.join(caseDirectory.path, 'managed-home')).create();
    for (final profile in <String?>[null, '', '   ', 'default']) {
      await expectRejected(
        () => OmpRuntime.start(
          executable: fixtureExecutable,
          workingDirectory: workDirectory,
          sessionDirectory: sessionDirectory,
          managedHome: home.path,
          profile: profile,
        ),
        'named profile',
      );
    }
  });

  test('research overlay requires task-only tools and a managed home', () async {
    final home =
        await Directory(p.join(caseDirectory.path, 'managed-home')).create();
    final config = await Directory(p.join(home.path, 'config')).create();
    final overlay = File(p.join(config.path, 'overlay.json'))
      ..writeAsStringSync('{}\n');
    final inside =
        (await Directory(p.join(home.path, 'project')).create()).path;
    Future<void> reject(
      Future<OmpRuntime> Function() start,
      String fragment,
    ) =>
        expectRejected(start, fragment);

    await reject(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: inside,
        sessionDirectory: sessionDirectory,
        managedHome: home.path,
        profile: 'research',
        configOverlay: overlay.path,
        tools: const <String>['bash'],
      ),
      'task-only',
    );
    await reject(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: inside,
        sessionDirectory: sessionDirectory,
        managedHome: home.path,
        profile: 'research',
        configOverlay: overlay.path,
        tools: const <String>['task', 'bash'],
      ),
      'task-only',
    );
    await reject(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: inside,
        sessionDirectory: sessionDirectory,
        profile: 'research',
        configOverlay: overlay.path,
        tools: const <String>['task'],
      ),
      'task-only',
    );
  });

  test('research overlay and cwd must be inside the managed home', () async {
    final home =
        await Directory(p.join(caseDirectory.path, 'managed-home')).create();
    final config = await Directory(p.join(home.path, 'config')).create();
    final overlay = File(p.join(config.path, 'overlay.json'))
      ..writeAsStringSync('{}\n');
    final inside =
        (await Directory(p.join(home.path, 'project')).create()).path;
    final foreign = File(p.join(caseDirectory.path, 'foreign-overlay.json'))
      ..writeAsStringSync('{}\n');

    await expectRejected(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: inside,
        sessionDirectory: sessionDirectory,
        managedHome: home.path,
        profile: 'research',
        configOverlay: foreign.path,
        tools: const <String>['task'],
      ),
      'inside its managed home',
    );
    await expectRejected(
      () => OmpRuntime.start(
        executable: fixtureExecutable,
        workingDirectory: workDirectory,
        sessionDirectory: sessionDirectory,
        managedHome: home.path,
        profile: 'research',
        configOverlay: overlay.path,
        tools: const <String>['task'],
      ),
      'inside its managed home',
    );
  });

  test('managed task-only launch keeps scoped args and leaks no secret env',
      () async {
    final home =
        await Directory(p.join(caseDirectory.path, 'managed-home')).create();
    final config = await Directory(p.join(home.path, 'config')).create();
    final overlay = File(p.join(config.path, 'overlay.json'))
      ..writeAsStringSync('{}\n');
    final inside =
        (await Directory(p.join(home.path, 'project')).create()).path;
    final active = await startFixture(
      workingDirectory: inside,
      profile: 'research',
      managedHome: home.path,
      configOverlay: overlay.path,
      tools: const <String>['task'],
    );

    final argv = _argv();
    expect(argv, contains('--mode=rpc-ui'));
    expect(argv, contains('--no-tools'));
    expect(argv, contains('--profile=research'));
    expect(argv, contains('--config=${await overlay.resolveSymbolicLinks()}'));
    expect(argv, contains('--tools=task'));
    expect(
      argv.where((argument) => '$argument'.startsWith('--tools=')),
      hasLength(1),
    );

    final environment = _childEnvironment();
    final keys = (environment['keys'] as List).cast<String>();
    final secretish = RegExp(
      'key|token|secret|password|credential|api',
      caseSensitive: false,
    );
    expect(
      keys.where(secretish.hasMatch),
      isEmpty,
      reason: 'no provider credential variables reach the child',
    );
    final canonicalHome = await home.resolveSymbolicLinks();
    expect(environment['home'], canonicalHome);
    if (Platform.isWindows) {
      expect(environment['userprofile'], canonicalHome);
      expect(environment['appdata'], canonicalHome);
      expect(environment['localappdata'], canonicalHome);
    }
    expect(active.isClosed, isFalse);
  });
}
