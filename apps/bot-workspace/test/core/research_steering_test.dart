// Integration regression for requirements 33–36 (work/specs/bot-workspace/
// requirements.md): a supplement that explicitly names the same bot and item
// joins the one active :research runtime; only the user utterance that runtime
// actually consumed, quoted in full, can authorize a scoped stop. A stop
// request is an ACK, not a stopped state; only a native aborted terminal makes
// the item stopped.
//
// The RPC child is a compiled test fixture (test/core/fixtures/research_omp.dart),
// not OMP. These checks prove host wiring and state transitions only, never
// native runtime acceptance. No credentials or real project files are used.

import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

const _supervisorId = 'supervisor';
const _directorId = 'director';
const _projectId = 'project';
const _itemId = 'research-item';
const _otherItemId = 'other-item';
const _researchInputId = 'research-input';
const _originId = 'origin';
const _researchText = 'Scoped read-only research on the public feed.';

Future<void> _waitFor(bool Function() condition, String description) async {
  final deadline = DateTime.now().add(const Duration(seconds: 5));
  while (DateTime.now().isBefore(deadline)) {
    if (condition()) return;
    await Future<void>.delayed(const Duration(milliseconds: 10));
  }
  fail('Timed out waiting for $description');
}

/// The Dart CLI of the SDK under test. An explicit override is honoured so the
/// same regression can be compiled with the pinned local SDK on Windows.
String _findDartCli() {
  final override = Platform.environment['BOT_WORKSPACE_TEST_DART'];
  if (override != null &&
      override.trim().isNotEmpty &&
      File(override).existsSync()) {
    return override;
  }
  final name = Platform.isWindows ? 'dart.exe' : 'dart';
  final resolved = Platform.resolvedExecutable;
  if (p.basename(resolved) == name) return resolved;
  var directory = p.dirname(resolved);
  for (var depth = 0; depth < 10; depth++) {
    for (final candidate in <String>[
      p.join(directory, 'bin', 'cache', 'dart-sdk', 'bin', name),
      p.join(directory, 'dart-sdk', 'bin', name),
    ]) {
      if (File(candidate).existsSync()) return candidate;
    }
    final parent = p.dirname(directory);
    if (parent == directory) break;
    directory = parent;
  }
  return name;
}

final class _Harness {
  _Harness(this.executable);

  final String executable;
  final Map<String, Object?> script = <String, Object?>{};
  final List<RuntimeRequest> requests = <RuntimeRequest>[];
  final List<OmpEvent> events = <OmpEvent>[];
  OmpRuntime? researchRuntime;

  /// Mirrors the production research composition: the request keeps its
  /// readOnly/researchTeam identity, while the child only registers the two
  /// read-scope host tools that main.dart allows for a research root.
  Future<OmpRuntime> start(RuntimeRequest request) async {
    requests.add(request);
    final work = Directory(request.workingDirectory);
    await File(p.join(work.path, 'research_omp_script.json')).writeAsString(
      jsonEncode(<String, Object?>{
        'sessionFile': p.join(request.sessionDirectory, 'research-session.json'),
        'sessionId': 'research-session-id',
        ...script,
      }),
    );
    final runtime = await OmpRuntime.start(
      executable: executable,
      workingDirectory: work.path,
      sessionDirectory: request.sessionDirectory,
      sessionId: request.sessionId,
      tools: request.team ? request.tools : const <String>[],
      businessTools: request.researchTeam
          ? request.businessTools
              .where((tool) =>
                  tool.name == 'workspace_read_project' ||
                  tool.name == 'workspace_stop_work')
              .toList()
          : request.businessTools,
      systemPrompt: request.systemPrompt,
    );
    if (request.researchTeam) researchRuntime = runtime;
    runtime.events.listen(events.add);
    return runtime;
  }

  List<Map<String, Object?>> _frames(String workDir, String phase) {
    final file = File(p.join(workDir, 'research_omp_record.ndjson'));
    if (!file.existsSync()) return <Map<String, Object?>>[];
    return file.readAsLinesSync()
        .where((line) => line.trim().isNotEmpty)
        .map((line) => jsonDecode(line) as Map<String, Object?>)
        .where((record) => record['phase'] == phase)
        .map((record) => record['value'] as Map<String, Object?>)
        .toList();
  }

  List<Map<String, Object?>> inbound(String workDir) => _frames(workDir, 'in');
  List<Map<String, Object?>> outbound(String workDir) => _frames(workDir, 'out');

  int abortCount(String workDir) =>
      inbound(workDir).where((frame) => frame['type'] == 'abort').length;

  Future<void> waitInbound(String workDir, int count, String type) => _waitFor(
        () => inbound(workDir).where((frame) => frame['type'] == type).length >= count,
        '$count inbound "$type" frames',
      );
}

Future<Map<String, Object?>> _stop(
  RuntimeRequest request,
  String itemId,
  String evidenceQuote,
  String callId,
) async {
  return await request.businessTools
      .singleWhere((tool) => tool.name == 'workspace_stop_work')
      .executeWithId!(
        <String, Object?>{'itemId': itemId, 'evidenceQuote': evidenceQuote},
        callId,
      );
}

void main() {
  late Directory temp;
  late Directory data;
  late Directory project;
  late Directory toolDirectory;
  late String fixtureExecutable;

  setUpAll(() async {
    toolDirectory =
        await Directory.systemTemp.createTemp('wok-research-fixture-');
    fixtureExecutable = p.join(
      toolDirectory.path,
      Platform.isWindows ? 'research_omp.exe' : 'research_omp',
    );
    final source = p.join(
      Directory.current.path,
      'test',
      'core',
      'fixtures',
      'research_omp.dart',
    );
    if (!File(source).existsSync()) {
      fail('Cannot locate research RPC fixture at $source '
          '(cwd ${Directory.current.path}).');
    }
    final compiled = await Process.run(_findDartCli(), <String>[
      'compile', 'exe', '-o', fixtureExecutable, source,
    ]);
    if (compiled.exitCode != 0) {
      fail('Could not compile research RPC fixture: ${compiled.stderr}');
    }
  });

  tearDownAll(() async {
    try {
      await toolDirectory.delete(recursive: true);
    } catch (_) {
      // A child on Windows may hold the file briefly. Temp only.
    }
  });

  setUp(() async {
    temp = await Directory.systemTemp.createTemp('wok-research-steer-');
    data = await Directory(p.join(temp.path, 'data')).create();
    project = await Directory(p.join(temp.path, 'project')).create();
  });

  tearDown(() async {
    try {
      await temp.delete(recursive: true);
    } catch (_) {
      // Temp only.
    }
  });

  Future<void> seed() async {
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    const supervisor = Bot(
      id: _supervisorId,
      name: '主管',
      persona: 'Coordinator',
    );
    const director = Bot(
      id: _directorId,
      name: 'Director',
      persona: 'Scoped read-only researcher',
      projectId: _projectId,
    );
    final projectRecord = Project(
      id: _projectId,
      name: 'Ordinary project',
      path: project.path,
    );
    const research = WorkItem(
      id: _itemId,
      title: 'Feed research',
      originBotId: _supervisorId,
      ownerBotId: _directorId,
      projectId: _projectId,
      sourceMessageId: _originId,
      status: WorkStatus.pending,
      authorization: WorkAuthorization.readOnly,
      detail: 'Read-only scope',
    );
    const other = WorkItem(
      id: _otherItemId,
      title: 'Different item',
      originBotId: _supervisorId,
      ownerBotId: _directorId,
      projectId: _projectId,
      status: WorkStatus.pending,
      authorization: WorkAuthorization.readOnly,
    );
    final origin = ChatMessage(
      id: _originId,
      botId: _supervisorId,
      author: MessageAuthor.user,
      text: _researchText,
      createdAt: DateTime.utc(2026, 1, 1),
      status: MessageStatus.complete,
      itemId: _itemId,
    );
    store.put('bot', supervisor.id, supervisor.toJson());
    store.put('bot', director.id, director.toJson());
    store.put('project', projectRecord.id, projectRecord.toJson());
    store.put('item', research.id, research.toJson());
    store.put('item', other.id, other.toJson());
    store.put(
      'message',
      origin.id,
      origin.toJson(),
      ownerId: _supervisorId,
      searchText: origin.text,
    );
    store.put('input', _researchInputId, <String, Object?>{
      'id': _researchInputId,
      'kind': 'research',
      'botId': _directorId,
      'originBotId': _supervisorId,
      'itemId': _itemId,
      'text': _researchText,
      'sourceMessageId': _originId,
      'state': 'pending',
    }, ownerId: 'pending');
    store.close();
  }

  Future<({WorkspaceController controller, _Harness harness, RuntimeRequest request})>
      openResearch() async {
    final harness = _Harness(fixtureExecutable);
    final controller = await WorkspaceController.open(
      data,
      startRuntime: harness.start,
    );
    addTearDown(controller.close);
    await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
    final request = harness.requests.single;
    await harness.waitInbound(request.workingDirectory, 1, 'prompt');
    return (controller: controller, harness: harness, request: request);
  }
  test(
    'a linked supplement steers the one read-only research runtime; only the '
    'consumed exact user words authorize stop',
    () async {
      await seed();
      final harness = _Harness(fixtureExecutable);
      final controller = await WorkspaceController.open(
        data,
        startRuntime: harness.start,
      );
      addTearDown(controller.close);

      await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
      final request = harness.requests.single;
      expect(request.readOnly, isTrue);
      expect(request.researchTeam, isTrue);
      expect(request.team, isFalse);
      expect(request.sessionKey, '$_directorId:$_itemId:research');
      expect(request.tools, isEmpty);
      await harness.waitInbound(request.workingDirectory, 1, 'prompt');

      // Production composition limits the research root to read + stop tools.
      final registered = harness
          .inbound(request.workingDirectory)
          .firstWhere((frame) => frame['type'] == 'set_host_tools');
      expect(
        (registered['tools'] as List)
            .map((tool) => (tool as Map)['name'])
            .toList(),
        unorderedEquals(<Object?>[
          'workspace_read_project',
          'workspace_stop_work',
        ]),
      );

      // Before the linked human utterance is consumed, no stop is authorized.
      final early = await _stop(request, _itemId, _researchText, 'early');
      expect(early['error'], isNotNull);
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));

      final supplement = 'Please stop this read-only research on the public feed.';
      final supplementId = await controller.send(
        _supervisorId,
        supplement,
        itemId: _itemId,
      );
      await harness.waitInbound(request.workingDirectory, 2, 'prompt');

      final marker = '[workspace-input:$supplementId]\n';
      await _waitFor(
        () => harness.events.any((event) {
          if (event.type != 'message_start') return false;
          final message = event.data['message'];
          final content = message is Map ? message['content'] : null;
          return content is String && content.startsWith(marker);
        }),
        'consumed message_start for the linked supplement',
      );

      expect(harness.requests, hasLength(1),
          reason: 'a linked supplement must reuse the active research runtime');
      final prompts = harness
          .inbound(request.workingDirectory)
          .where((frame) => frame['type'] == 'prompt')
          .toList();
      expect(prompts, hasLength(2));
      final steer = prompts.last;
      expect(steer['streamingBehavior'], 'steer');
      expect(steer['message'], startsWith(marker));
      expect(steer['message'], contains(supplement));

      // Wrong item, and a substring instead of the entire consumed utterance.
      final wrongItem = await _stop(request, _otherItemId, supplement, 'wrong');
      expect(wrongItem['error'], isNotNull);
      final partial = await _stop(
        request,
        _itemId,
        'stop this read-only research',
        'partial',
      );
      expect(partial['error'], isNotNull);
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));

      // A scoped, exactly-quoted request is acknowledged, not stopped.
      final accepted = await _stop(request, _itemId, supplement, 'accepted');
      expect(accepted['status'], 'stopRequested');
      expect(accepted['stopped'], isFalse);
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));
      final repeat = await _stop(request, _itemId, supplement, 'repeat');
      expect(repeat['error'], isNotNull,
          reason: 'the same execution cannot authorize a second stop');

      await harness.waitInbound(request.workingDirectory, 1, 'abort');
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped),
          reason: 'a native abort command alone is not a stopped terminal');

      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emulateAbort': true},
      );
      await _waitFor(
        () => controller.item(_itemId)?.status == WorkStatus.stopped,
        'native aborted terminal',
      );
    },
  );

  test(
    'a different item and ordinary chat stay out of the research runtime; '
    'reopen does not replay delivered work',
    () async {
      await seed();
      final harness = _Harness(fixtureExecutable);
      final controller = await WorkspaceController.open(
        data,
        startRuntime: harness.start,
      );
      addTearDown(controller.close);

      await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
      final researchRequest = harness.requests.single;
      await harness.waitInbound(researchRequest.workingDirectory, 1, 'prompt');
      final researchPromptCount = harness
          .inbound(researchRequest.workingDirectory)
          .where((frame) => frame['type'] == 'prompt')
          .length;

      await controller.send(
        _supervisorId,
        'Different item, ordinary read.',
        itemId: _otherItemId,
      );
      await _waitFor(() => harness.requests.length >= 2, 'other-item launch');
      expect(harness.requests[1].sessionKey, '$_directorId:$_otherItemId:read');
      expect(harness.requests[1].researchTeam, isFalse);
      expect(harness.requests[1].readOnly, isTrue);

      await controller.send(_supervisorId, 'Plain chat, no item.');
      await _waitFor(() => harness.requests.length >= 3, 'ordinary chat launch');
      expect(harness.requests[2].sessionKey, '$_supervisorId:chat:read');
      expect(
        harness
            .inbound(researchRequest.workingDirectory)
            .where((frame) => frame['type'] == 'prompt')
            .length,
        researchPromptCount,
        reason: 'neither different item nor ordinary chat may join research',
      );

      // Same item, but the opposite originating chat must not join research.
      await controller.send(
        _directorId,
        'Same item, opposite chat.',
        itemId: _itemId,
      );
      await Future<void>.delayed(const Duration(milliseconds: 50));
      expect(harness.requests, hasLength(3));
      expect(
        harness
            .inbound(researchRequest.workingDirectory)
            .where((frame) => frame['type'] == 'prompt')
            .length,
        researchPromptCount,
        reason: 'a message from the opposite chat cannot steer research',
      );

      final launches = harness.requests.length;
      await controller.close();
      final reopened = await WorkspaceController.open(
        data,
        startRuntime: (_) async {
          throw StateError('Reopen must not replay delivered research work');
        },
      );
      addTearDown(reopened.close);
      await Future<void>.delayed(const Duration(milliseconds: 50));
      expect(harness.requests, hasLength(launches));
      expect(reopened.item(_itemId)?.status, isNot(WorkStatus.stopped));
      expect(
        reopened.items(_directorId).map((work) => work.id).toSet(),
        <String>{_itemId, _otherItemId},
        reason: 'no second work item is created on reopen',
      );
    },
  );


  // A linked, standalone "停" is a host-side stop instruction: it goes through
  // the same native steer as any supplement, then one host abort. Trailing
  // Chinese/ASCII punctuation and surrounding whitespace do not change it.
  for (final stopText in <String>[
    '停',
    '停。',
    '停！',
    '停!',
    '停．',
    '停.',
    ' 停 ',
    '停\n',
  ]) {
    test(
      'exact linked ${jsonEncode(stopText)} steers once and aborts once '
      'without a model tool',
      () async {
        await seed();
        final opened = await openResearch();
        final controller = opened.controller;
        final harness = opened.harness;
        final request = opened.request;
        final workDir = request.workingDirectory;

        final messageId = await controller.send(
          _supervisorId,
          stopText,
          itemId: _itemId,
        );
        await harness.waitInbound(workDir, 2, 'prompt');
        final prompts = harness
            .inbound(workDir)
            .where((frame) => frame['type'] == 'prompt')
            .toList();
        expect(harness.requests, hasLength(1));
        expect(prompts.last['streamingBehavior'], 'steer');
        expect(
          prompts.last['message'],
          startsWith('[workspace-input:$messageId]\n'),
        );

        await harness.waitInbound(workDir, 1, 'abort');
        await _waitFor(() => harness.abortCount(workDir) == 1, 'a single abort');
        expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped),
            reason: 'ACK and the abort command are not a stopped terminal');
        expect(
          <Map<String, Object?>>[
            ...harness.inbound(workDir),
            ...harness.outbound(workDir),
          ].where(
            (frame) =>
                frame['type'] == 'host_tool_call' ||
                frame['type'] == 'host_tool_result',
          ),
          isEmpty,
          reason: 'standalone stop must not be routed through a model tool',
        );

        await harness.researchRuntime!.command(
          'get_session_stats',
          const <String, Object?>{'emulateStandaloneAbort': true},
        );
        await _waitFor(
          () => controller.item(_itemId)?.status == WorkStatus.stopped,
          'standalone aborted terminal',
        );
        expect(harness.abortCount(workDir), 1);
      },
    );
  }

  test(
    'original completed with only the stop steer aborted settles completed, '
    'not stopped',
    () async {
      await seed();
      final opened = await openResearch();
      final controller = opened.controller;
      final harness = opened.harness;
      final workDir = opened.request.workingDirectory;

      await controller.send(_supervisorId, '停', itemId: _itemId);
      await harness.waitInbound(workDir, 2, 'prompt');
      await harness.waitInbound(workDir, 1, 'abort');
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));

      // Completion race: the targeted original turn finished, only the
      // stop-message steer is aborted and settles.
      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emulateAbort': true},
      );
      await _waitFor(
        () => controller.item(_itemId)?.status == WorkStatus.completed,
        'completed terminal after the stop-steer race',
      );
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));
    },
  );

  test(
    'quoted, negated, partial-scope and wrong-chat messages never host-abort',
    () async {
      await seed();
      final opened = await openResearch();
      final controller = opened.controller;
      final harness = opened.harness;
      final workDir = opened.request.workingDirectory;
      var prompts = 1;

      for (final text in <String>[
        '“停”',
        '他说“停”',
        '不要停',
        '停页脚',
        '先别停页脚',
        '请停下这项研究',
      ]) {
        await controller.send(_supervisorId, text, itemId: _itemId);
        prompts++;
        await harness.waitInbound(workDir, prompts, 'prompt');
        await Future<void>.delayed(const Duration(milliseconds: 20));
        expect(harness.abortCount(workDir), 0,
            reason: '${jsonEncode(text)} is not a standalone stop');
        expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));
      }

      // The exact same text from the opposite originating chat is not linked
      // to this research run: neither steer nor host abort may follow.
      await controller.send(_directorId, '停', itemId: _itemId);
      await Future<void>.delayed(const Duration(milliseconds: 50));
      expect(
        harness.inbound(workDir).where((frame) => frame['type'] == 'prompt').length,
        prompts,
      );
      expect(harness.abortCount(workDir), 0);
    },
  );

  test(
    'a separate settlement before the final aborted result stops only after '
    'that result',
    () async {
      await seed();
      final harness = _Harness(fixtureExecutable);
      final controller = await WorkspaceController.open(
        data,
        startRuntime: harness.start,
      );
      addTearDown(controller.close);
      await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
      final workDir = harness.requests.single.workingDirectory;
      await harness.waitInbound(workDir, 1, 'prompt');

      await controller.send(_supervisorId, '停', itemId: _itemId);
      await harness.waitInbound(workDir, 2, 'prompt');
      await harness.waitInbound(workDir, 1, 'abort');
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped),
          reason: 'ACK and the abort command alone never stop the item');

      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emitSettledThenAborted': true},
      );
      await _waitFor(
        () => controller.item(_itemId)?.status == WorkStatus.stopped,
        'settlement followed by aborted results',
      );
      final out = harness.outbound(workDir);
      expect(
        out.indexWhere((frame) => frame['type'] == 'session_settled'),
        lessThan(out.lastIndexWhere((frame) => frame['type'] == 'prompt_result')),
        reason: 'settlement is a separate frame before the final result',
      );
      expect(harness.abortCount(workDir), 1);
    },
  );

  test(
    'aborted results without true settlement stay uncertain until a late '
    'separate settlement',
    () async {
      await seed();
      final harness = _Harness(fixtureExecutable);
      final controller = await WorkspaceController.open(
        data,
        startRuntime: harness.start,
      );
      addTearDown(controller.close);
      await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
      final workDir = harness.requests.single.workingDirectory;
      await harness.waitInbound(workDir, 1, 'prompt');

      await controller.send(_supervisorId, '停', itemId: _itemId);
      await harness.waitInbound(workDir, 2, 'prompt');
      await harness.waitInbound(workDir, 1, 'abort');
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));

      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emitAbortedResults': true},
      );
      await _waitFor(
        () => harness
                .outbound(workDir)
                .where((frame) => frame['type'] == 'prompt_result')
                .length >=
            2,
        'both aborted results on the wire',
      );
      await Future<void>.delayed(const Duration(milliseconds: 30));
      expect(
        controller.item(_itemId)?.status,
        WorkStatus.uncertain,
        reason: 'ACKs plus aborted results without settlement are not a stop',
      );
      expect(controller.item(_itemId)?.status, isNot(WorkStatus.stopped));

      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emitSettled': true},
      );
      await _waitFor(
        () => controller.item(_itemId)?.status == WorkStatus.stopped,
        'late true settlement',
      );
    },
  );

  test(
    'a separate settlement shipped before the steer ACK never stops on ACK '
    'alone',
    () async {
      await seed();
      final harness = _Harness(fixtureExecutable);
      harness.script['earlySettlementBeforeSteerAck'] = true;
      final controller = await WorkspaceController.open(
        data,
        startRuntime: harness.start,
      );
      addTearDown(controller.close);
      await _waitFor(() => harness.requests.isNotEmpty, 'research launch');
      final workDir = harness.requests.single.workingDirectory;
      await harness.waitInbound(workDir, 1, 'prompt');

      await controller.send(
        _supervisorId,
        'Please review the read-only scope.',
        itemId: _itemId,
      );
      await harness.waitInbound(workDir, 2, 'prompt');
      final steerId = harness
          .inbound(workDir)
          .where((frame) => frame['type'] == 'prompt')
          .last['id'];
      await _waitFor(
        () => harness.outbound(workDir).any(
          (frame) => frame['type'] == 'response' && frame['id'] == steerId,
        ),
        'delayed steer ACK',
      );
      final out = harness.outbound(workDir);
      expect(
        out.indexWhere((frame) => frame['type'] == 'session_settled'),
        lessThan(
          out.indexWhere(
            (frame) => frame['type'] == 'response' && frame['id'] == steerId,
          ),
        ),
        reason: 'the child ships settlement before the steer ACK',
      );
      expect(controller.item(_itemId)?.status, WorkStatus.running);
      await harness.researchRuntime!.command(
        'get_session_stats',
        const <String, Object?>{'emitCompletedResults': true},
      );
      await _waitFor(
        () => controller.item(_itemId)?.status == WorkStatus.completed,
        'pre-ACK settlement survives admission and completes after results',
      );
      expect(harness.abortCount(workDir), 0);
    },
  );
}
