import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/ui/message_tile.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// Main-approved presentation: a persisted Core model failure is shown as a
// per-chat nonblocking notice with the existing settings callback as its CTA.
// The fixture writes only the sanitized outcome record; no runtime is started
// and no ACK/reconcile/retry path is exercised to produce the notice.
Future<WorkspaceController> _openFixture(Directory data) async {
  const rejectedBotId = 'rejected';
  const healthyBotId = 'healthy';
  const projectId = 'project';
  final created = DateTime.utc(2026, 1, 1);
  const rejectedBot = Bot(
    id: rejectedBotId,
    name: '被拒绝的联系人',
    persona: '统筹项目',
    projectId: projectId,
  );
  const healthyBot = Bot(
    id: healthyBotId,
    name: '正常的联系人',
    persona: '普通成员',
    projectId: projectId,
  );
  const project = Project(id: projectId, name: 'website 项目', path: '.');
  final messages = <ChatMessage>[
    ChatMessage(
      id: 'msg-uncertain',
      botId: rejectedBotId,
      author: MessageAuthor.user,
      text: '送达待核对的原始消息',
      createdAt: created,
      status: MessageStatus.uncertain,
    ),
    ChatMessage(
      id: 'msg-failed',
      botId: rejectedBotId,
      author: MessageAuthor.user,
      text: '未送达的原始消息',
      createdAt: created,
      status: MessageStatus.failed,
    ),
  ];

  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('project', project.id, project.toJson());
    store.put('bot', rejectedBot.id, rejectedBot.toJson());
    store.put('bot', healthyBot.id, healthyBot.toJson());
    for (final message in messages) {
      store.put(
        'message',
        message.id,
        message.toJson(),
        ownerId: message.botId,
        searchText: message.text,
      );
    }
    store.put('modelFailure', rejectedBotId, <String, dynamic>{
      'reason': 'authentication',
      'runtimeBotId': rejectedBotId,
    });
  } finally {
    store.close();
  }

  return WorkspaceController.open(
    data,
    startRuntime: (_) async =>
        throw StateError('No runtime in authentication notice test'),
  );
}

void main() {
  testWidgets('authentication notice is per-chat, nonblocking, and keeps the composer usable',
      (tester) async {
    final (data, host) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('auth-notice-');
      try {
        return (data, await _openFixture(data));
      } catch (_) {
        await data.delete(recursive: true);
        rethrow;
      }
    }))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    var settingsOpens = 0;
    await tester.pumpWidget(
      MaterialApp(
        theme: ThemeData(
          platform: TargetPlatform.windows,
          splashFactory: InkRipple.splashFactory,
        ),
        home: Workspace(
          controller: host,
          onSettings: () => settingsOpens++,
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(host.modelAuthenticationRejected('rejected'), isTrue);
    expect(host.modelAuthenticationRejected('healthy'), isFalse);
    expect(find.text('模型服务拒绝了当前凭据。'), findsOneWidget);
    final cta = find.widgetWithText(TextButton, '打开模型设置');
    expect(cta, findsOneWidget);

    // The notice does not replace the existing reconcile or retry affordances.
    expect(find.text('核对送达状态'), findsOneWidget);
    expect(find.byKey(MessageTile.retryKey), findsOneWidget);

    // The composer still accepts input while the notice is visible.
    final input = find.byKey(const Key('composer-input'));
    await tester.tap(input);
    await tester.enterText(input, '仍可输入 NEEDLE');
    await tester.pump();
    expect(tester.widget<TextField>(input).controller!.text, '仍可输入 NEEDLE');
    expect(find.byKey(const Key('composer-send')), findsOneWidget);

    final statusesBefore = host.messages('rejected').map((m) => m.status).toList();
    await tester.tap(cta.hitTestable());
    await tester.pump();
    expect(settingsOpens, 1);
    expect(host.messages('rejected').map((m) => m.status).toList(), statusesBefore);
    expect(find.text('模型服务拒绝了当前凭据。'), findsOneWidget);

    // Switching bots scopes the notice to the active chat only.
    await tester.tap(find.widgetWithText(ListTile, '正常的联系人').hitTestable());
    await tester.pumpAndSettle();
    expect(find.text('模型服务拒绝了当前凭据。'), findsNothing);
    expect(find.widgetWithText(TextButton, '打开模型设置'), findsNothing);

    await tester.tap(find.widgetWithText(ListTile, '被拒绝的联系人').hitTestable());
    await tester.pumpAndSettle();
    expect(find.text('模型服务拒绝了当前凭据。'), findsOneWidget);

    expect(tester.takeException(), isNull);
    await tester.pumpWidget(const SizedBox.shrink());
  });
}
