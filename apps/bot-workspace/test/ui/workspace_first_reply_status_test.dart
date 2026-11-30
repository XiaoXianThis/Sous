// Requirements 28–29 / design 33–34: the acknowledged first-reply hint is a
// nonblocking, per-chat notice. It must not become a message, a stop control or
// a retry affordance, and normal chat sending stays available.
//
// `WorkspaceController` is final and `Workspace` takes it concretely, so no
// subclass double is possible. The existing scripted RPC child
// (`test/runtime/fake_omp.dart`, as used by the adapter contract tests) is
// compiled once and prelaunched in `tester.runAsync`. Every real operation —
// fixture setup, the tap that starts the controller scheduler, the gate the
// launcher awaits, and controller close — stays in the real zone; the test zone
// only pumps and asserts. No new executable or harness is added.

import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:bot_workspace/ui/message_tile.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

const String _waiting = '消息已送达，等待模型回复';
const String _supervisorId = 'supervisor';
const String _directorId = 'director';
const String _supervisorName = '主管';
const String _directorName = '项目负责人';
const String _replyText = '这是模型的第一条回复。';

/// Same tap discipline as the working recovery UI fixture: the widget tap and
/// the async chain it starts run in the real zone, not under the fake clock.
Future<void> _tap(WidgetTester tester, Finder finder) async {
  await tester.ensureVisible(finder);
  await tester.pump();
  await tester.runAsync(() => tester.tap(finder));
  await tester.pump();
}

String _dartCli() {
  final executableName = Platform.isWindows ? 'dart.exe' : 'dart';
  final resolved = Platform.resolvedExecutable;
  if (p.basename(resolved) == executableName) return resolved;
  var directory = p.dirname(resolved);
  for (var depth = 0; depth < 10; depth++) {
    for (final candidate in <String>[
      p.join(directory, 'bin', 'cache', 'dart-sdk', 'bin', executableName),
      p.join(directory, 'dart-sdk', 'bin', executableName),
    ]) {
      if (File(candidate).existsSync()) return candidate;
    }
    final parent = p.dirname(directory);
    if (parent == directory) break;
    directory = parent;
  }
  return executableName;
}

Future<String> _compileScriptedChild(Directory toolDirectory) async {
  final source = p.join(
    Directory.current.path,
    'test',
    'runtime',
    'fake_omp.dart',
  );
  if (!File(source).existsSync()) {
    fail('Missing existing scripted RPC fixture at $source.');
  }
  final executable = p.join(
    toolDirectory.path,
    Platform.isWindows ? 'fake_omp.exe' : 'fake_omp',
  );
  final result = await Process.run(_dartCli(), <String>[
    'compile', 'exe', '-o', executable, source,
  ]);
  if (result.exitCode != 0) {
    fail('Could not compile the existing fake OMP fixture: ${result.stderr}');
  }
  return executable;
}

/// Polls real controller state inside the real zone; the test zone is then
/// pumped once so the ListenableBuilder renders the settled state.
Future<void> _awaitReal(WidgetTester tester, bool Function() done) async {
  await tester.runAsync(() async {
    for (var i = 0; i < 100; i++) {
      if (done()) return;
      await Future<void>.delayed(const Duration(milliseconds: 20));
    }
  });
  await tester.pump();
}

final class _Fixture {
  _Fixture(this.controller, this.release);
  final WorkspaceController controller;
  final void Function() release;
}

/// Entirely invoked inside `tester.runAsync`. The gate is created here, awaited
/// by the launcher here, and released only from this real zone. With [gated]
/// false the acknowledgement is immediately available for an ordinary send.
Future<_Fixture> _openController(
  Directory data,
  String executable,
  Map<String, Object?> script, {
  bool gated = false,
  String? unavailableChat,
}) async {
  final gate = Completer<void>();
  if (!gated) gate.complete();

  final work = await Directory(p.join(data.path, 'run')).create(recursive: true);
  final sessions =
      await Directory(p.join(data.path, 'sessions')).create(recursive: true);
  await File(p.join(work.path, 'fake_omp_script.json'))
      .writeAsString(jsonEncode(script));
  final runtime = await OmpRuntime.start(
    executable: executable,
    workingDirectory: work.path,
    sessionDirectory: sessions.path,
  );

  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('bot', _supervisorId, const Bot(
      id: _supervisorId, name: _supervisorName, persona: '协调长期 Bot',
    ).toJson());
    store.put('bot', _directorId, const Bot(
      id: _directorId, name: _directorName, persona: '统筹项目',
    ).toJson());
  } finally {
    store.close();
  }
  final controller = await WorkspaceController.open(
    data,
    startRuntime: (request) async {
      if (unavailableChat != null &&
          request.sessionKey == '$unavailableChat:chat:read') {
        throw const OmpRpcException(
          type: 'transport',
          code: 'start_failed',
          delivery: OmpRpcDelivery.definitelyNotSent,
          message: 'Isolated runtime failed to launch',
        );
      }
      await gate.future;
      return runtime;
    },
  );
  void release() {
    if (!gate.isCompleted) gate.complete();
  }

  return _Fixture(controller, release);
}

Widget _host(WorkspaceController controller) => MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Workspace(controller: controller, onSettings: () {}),
    );

/// The scripted child's default `response` for the correlated prompt id is
/// Core's ACK: `_admitted` records that request id with no terminal result.
/// With no prompt_result and no assistant frame the real execution stays
/// genuinely between ACK and first visible output.
Map<String, Object?> _ackOnlyScript() => const <String, Object?>{};

void main() {
  late Directory toolDirectory;
  late String executable;

  setUpAll(() async {
    toolDirectory = await Directory.systemTemp.createTemp('first-reply-tool-');
    executable = await _compileScriptedChild(toolDirectory);
  });

  tearDownAll(() async {
    try {
      await toolDirectory.delete(recursive: true);
    } catch (_) {
      // A still-exiting child may hold the fixture executable briefly.
    }
  });

  testWidgets('acknowledged waiting is per-chat, nonblocking and adds no message or stop control',
      (tester) async {
    final (data, fixture) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('first-reply-ack-');
      try {
        return (
          data,
          await _openController(data, executable, _ackOnlyScript(), gated: true),
        );
      } catch (_) {
        await data.delete(recursive: true);
        rethrow;
      }
    }))!;
    final host = fixture.controller;
    addTearDown(() => data.delete(recursive: true));
    // Release and close together in the real zone: transport close uses timers
    // and must not wait on a fake-clock prompt stream.
    addTearDown(() => tester.runAsync(() async {
          fixture.release();
          await host.close();
        }));

    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_host(host));
    await tester.pumpAndSettle();

    expect(host.awaitingFirstReply(_supervisorId), isFalse);
    expect(host.awaitingFirstReply(_directorId), isFalse);
    expect(find.text(_waiting), findsNothing);

    // The composer stays an ordinary message composer before the ACK.
    final input = find.byKey(const Key('composer-input'));
    await tester.tap(input);
    await tester.enterText(input, '送达后等待首条回复 NEEDLE');
    await tester.pump();
    expect(tester.widget<TextField>(input).controller!.text,
        '送达后等待首条回复 NEEDLE');
    expect(find.byKey(const Key('composer-send')), findsOneWidget);
    expect(find.text('停止'), findsNothing);
    expect(find.byIcon(Icons.stop), findsNothing);

    final before = host.messages(_supervisorId).length;
    await _tap(tester, find.byKey(const Key('composer-send')));
    // The launcher is held: the message is stored, but no ACK has arrived.
    expect(host.awaitingFirstReply(_supervisorId), isFalse);
    expect(find.text(_waiting), findsNothing);
    expect(host.messages(_supervisorId).length, before + 1);
    expect(find.byKey(MessageTile.retryKey), findsNothing);

    await tester.runAsync(() async {
      fixture.release();
      await Future<void>.delayed(const Duration(milliseconds: 20));
    });
    await _awaitReal(tester, () => host.awaitingFirstReply(_supervisorId));

    expect(host.awaitingFirstReply(_supervisorId), isTrue);
    expect(find.text(_waiting), findsOneWidget);
    expect(
      find.ancestor(
        of: find.text(_waiting),
        matching: find.byWidgetPredicate(
          (widget) => widget is Semantics && widget.properties.liveRegion == true,
        ),
      ),
      findsOneWidget,
    );
    // The notice is presentation only: no bubble, red retry or stop control.
    expect(host.messages(_supervisorId).length, before + 1);
    expect(find.byKey(MessageTile.retryKey), findsNothing);
    expect(find.text('停止'), findsNothing);
    expect(find.byIcon(Icons.stop), findsNothing);
    expect(find.byKey(const Key('composer-input')), findsOneWidget);
    expect(find.byKey(const Key('composer-send')), findsOneWidget);

    // A different Bot's ordinary chat stays clean while this one waits.
    await _tap(tester, find.widgetWithText(ListTile, _directorName).hitTestable());
    await tester.pumpAndSettle();
    expect(host.awaitingFirstReply(_directorId), isFalse);
    expect(host.awaitingFirstReply(_supervisorId), isTrue);
    expect(find.text(_waiting), findsNothing);
    expect(find.byKey(const Key('composer-send')), findsOneWidget);

    await _tap(tester, find.widgetWithText(ListTile, _supervisorName).hitTestable());
    await tester.pumpAndSettle();
    expect(find.text(_waiting), findsOneWidget);

    expect(tester.takeException(), isNull);
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('first visible assistant output clears the waiting status', (tester) async {
    final (data, fixture) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('first-reply-output-');
      try {
        final script = <String, Object?>{
          'onCommand': <String, Object?>{
            'prompt': <Object?>[
              <String, Object?>{
                'type': 'message_end',
                'messageId': 'first-reply',
                'message': <String, Object?>{
                  'role': 'assistant',
                  'content': <Object?>[
                    <String, Object?>{'type': 'text', 'text': _replyText},
                  ],
                  'stopReason': 'stop',
                },
              },
            ],
          },
        };
        return (data, await _openController(data, executable, script));
      } catch (_) {
        await data.delete(recursive: true);
        rethrow;
      }
    }))!;
    final host = fixture.controller;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(() => tester.runAsync(() async {
          fixture.release();
          await host.close();
        }));

    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_host(host));
    await tester.pumpAndSettle();

    final input = find.byKey(const Key('composer-input'));
    await tester.tap(input);
    await tester.enterText(input, '请给出第一条回复');
    await _tap(tester, find.byKey(const Key('composer-send')));
    await _awaitReal(
      tester,
      () => host.searchMessages(_replyText, botId: _supervisorId).isNotEmpty,
    );

    // Once the query is false again the hint disappears, without adding a
    // stop/retry affordance or locking the composer.
    expect(find.text(_replyText), findsOneWidget);
    expect(host.awaitingFirstReply(_supervisorId), isFalse);
    expect(find.text(_waiting), findsNothing);
    expect(find.byKey(MessageTile.retryKey), findsNothing);
    expect(find.text('停止'), findsNothing);
    expect(find.byKey(const Key('composer-send')), findsOneWidget);
    await tester.enterText(input, '继续输入 NEEDLE');
    await tester.pump();
    expect(tester.widget<TextField>(input).controller!.text, '继续输入 NEEDLE');

    expect(tester.takeException(), isNull);
    await tester.pumpWidget(const SizedBox.shrink());
  });

  testWidgets('a confirmed disconnect only appears in the affected chat', (tester) async {
    const banner = '与运行时断开连接。仍可输入和发送。';
    final (data, fixture) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('chat-connection-');
      try {
        return (data, await _openController(
          data, executable, _ackOnlyScript(), unavailableChat: _supervisorId,
        ));
      } catch (_) {
        await data.delete(recursive: true);
        rethrow;
      }
    }))!;
    final host = fixture.controller;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(() => tester.runAsync(host.close));
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_host(host));
    await tester.pumpAndSettle();
    expect(find.text(banner), findsNothing);

    final input = find.byKey(const Key('composer-input'));
    final send = find.byKey(const Key('composer-send'));
    await tester.enterText(input, 'Message to disconnected chat');
    await _tap(tester, send);
    await _awaitReal(tester, () => host.runtimeDisconnected(_supervisorId));
    expect(find.text(banner), findsOneWidget);
    expect(host.runtimeDisconnected(_directorId), isFalse);

    await _tap(tester, find.widgetWithText(ListTile, _directorName).hitTestable());
    expect(find.text(banner), findsNothing);
    await tester.enterText(input, 'Message to connected chat');
    await _tap(tester, send);
    await _awaitReal(tester, () => host.awaitingFirstReply(_directorId));
    expect(host.awaitingFirstReply(_directorId), isTrue);
    expect(find.text(banner), findsNothing);

    await _tap(tester, find.widgetWithText(ListTile, _supervisorName).hitTestable());
    expect(find.text(banner), findsOneWidget);
    expect(host.runtimeDisconnected(_supervisorId), isTrue);
    await tester.pumpWidget(const SizedBox.shrink());
  });
}
