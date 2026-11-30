import 'dart:async';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// Requirements 25, 28 and 33–35: open C's inspector from the chat, quote a
// finding, and preserve the draft and its destination across contact changes.
// Seed historical records only. All actions below go through the real widget.
Future<WorkspaceController> _openFixture(
  Directory data,
  RuntimeStarter startRuntime,
) async {
  const director = Bot(id: 'director', name: '项目负责人', persona: '统筹项目');
  const item = WorkItem(
    id: 'release',
    title: '检查发布范围',
    originBotId: 'supervisor',
    ownerBotId: 'director',
    sourceMessageId: 'request',
    status: WorkStatus.completed,
    authorization: WorkAuthorization.readOnly,
  );
  final request = ChatMessage(
    id: 'request',
    botId: 'supervisor',
    author: MessageAuthor.user,
    text: '请检查发布范围',
    createdAt: DateTime.utc(2026, 1, 1),
    status: MessageStatus.delivered,
    itemId: item.id,
  );
  const lead = WorkTask(
    id: 'lead',
    itemId: 'release',
    title: '发布组长',
    status: WorkStatus.completed,
  );
  const member = WorkTask(
    id: 'member',
    itemId: 'release',
    parentId: 'lead',
    title: '发布组员',
    status: WorkStatus.completed,
    detail: '仅发布编辑过的页面',
  );
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('bot', 'supervisor', const Bot(
      id: 'supervisor', name: '主管', persona: '协调工作',
    ).toJson());
    store.put('bot', director.id, director.toJson());
    store.put('message', request.id, request.toJson(), ownerId: request.botId);
    store.put('item', item.id, item.toJson());
    store.put('task', lead.id, lead.toJson());
    store.put('task', member.id, member.toJson());
  } finally {
    store.close();
  }
  return WorkspaceController.open(data, startRuntime: startRuntime);
}

void main() {
  testWidgets('C inspector, finding quote and contact drafts stay independent', (
    tester,
  ) async {
    final destinations = <String>[];
    final (data, host) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('inspector-journey-');
      try {
        final host = await _openFixture(data, (request) async {
          destinations.add(request.sessionKey);
          throw const OmpRpcException(
            type: 'transport',
            code: 'start_failed',
            delivery: OmpRpcDelivery.definitelyNotSent,
            message: 'Runtime unavailable',
          );
        });
        return (data, host);
      } catch (_) {
        await data.delete(recursive: true);
        rethrow;
      }
    }))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await tester.binding.setSurfaceSize(const Size(1200, 720));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Workspace(controller: host, onSettings: () {}),
    ));
    await tester.pumpAndSettle();

    final input = find.byKey(const Key('composer-input'));
    final quoted = find.byKey(const Key('composer-reference'));
    final inspector = find.text('团队现场');
    final contact = find.widgetWithText(ListTile, '项目负责人');
    final supervisor = find.widgetWithText(ListTile, '主管');
    expect(inspector, findsNothing);
    await tester.tap(find.text('检查发布范围').hitTestable());
    await tester.pumpAndSettle();
    expect(inspector, findsOneWidget);
    expect(
      find.bySemanticsLabel(RegExp('事项 检查发布范围，负责人 项目负责人')),
      findsOneWidget,
    );
    expect(find.text('发布组长'), findsOneWidget);
    expect(find.text('发布组员'), findsOneWidget);
    expect(quoted, findsNothing, reason: 'Opening the inspector is not quoting');

    await tester.tap(find.text('引用此发现').hitTestable());
    await tester.pumpAndSettle();
    expect(find.text('引用：任务发现：发布组员 · 仅发布编辑过的页面'), findsOneWidget);
    await tester.enterText(input, '请保持这个发布范围');
    await tester.tap(contact);
    await tester.pumpAndSettle();
    expect(quoted, findsNothing);
    expect(inspector, findsNothing);
    await tester.enterText(input, '另外一条私聊的草稿');

    await tester.tap(supervisor);
    await tester.pumpAndSettle();
    expect(find.text('请保持这个发布范围'), findsOneWidget);
    expect(quoted, findsOneWidget);
    await tester.sendKeyEvent(LogicalKeyboardKey.escape);
    await tester.pumpAndSettle();
    expect(inspector, findsNothing);
    expect(quoted, findsOneWidget);

    // In compact mode a task quote must expose the composer again, rather
    // than leaving the send control behind the overlay.
    await tester.binding.setSurfaceSize(const Size(760, 560));
    await tester.pumpAndSettle();
    await tester.tap(find.text('检查发布范围').hitTestable());
    await tester.pumpAndSettle();
    expect(inspector, findsOneWidget);
    await tester.tap(find.text('引用此发现').hitTestable());
    await tester.pumpAndSettle();
    expect(input.hitTestable(), findsOneWidget);
    expect(find.byTooltip('发送').hitTestable(), findsOneWidget);
    expect(quoted, findsOneWidget);
    await tester.binding.setSurfaceSize(const Size(1200, 720));
    await tester.pumpAndSettle();

    await tester.tap(input);
    await tester.runAsync(() async {
      if (host.runtimeDisconnected('supervisor')) return;
      final disconnected = Completer<void>();
      void observe() {
        if (host.runtimeDisconnected('supervisor') && !disconnected.isCompleted) {
          disconnected.complete();
        }
      }

      host.addListener(observe);
      try {
        await tester.sendKeyEvent(LogicalKeyboardKey.enter);
        await disconnected.future.timeout(const Duration(seconds: 2));
      } finally {
        host.removeListener(observe);
      }
    });
    await tester.pumpAndSettle();
    expect(find.text('引用任务发现'), findsOneWidget);
    expect(destinations, [startsWith('director:release:')]);
    expect(quoted, findsNothing);
    await tester.tap(contact);
    await tester.pumpAndSettle();
    expect(find.text('另外一条私聊的草稿'), findsOneWidget);
    expect(find.text('请保持这个发布范围'), findsNothing);
    expect(tester.takeException(), isNull);
    await tester.pumpWidget(const SizedBox.shrink());
  });
}
