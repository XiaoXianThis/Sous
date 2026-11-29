import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// Requirements 20/21: a decision chain stays visible with its correction and
// revocation history. Seed only final SQLite records; no runtime is started.
Future<WorkspaceController> _openFixture(Directory data) async {
  const projectId = 'website';
  const botId = 'director';
  final created = DateTime.utc(2026, 1, 1);
  const bot = Bot(
    id: botId,
    name: '项目负责人',
    persona: '统筹项目',
    projectId: projectId,
  );
  const project = Project(id: projectId, name: 'website 项目', path: '.');
  final messages = <ChatMessage>[
    for (final entry in <String, String>{
      'a': '请记录第一条方向',
      'b': '请记录第二条方向',
      'c': '请记录第三条方向',
      'd': '请记录第四条方向',
    }.entries)
      ChatMessage(
        id: 'msg-${entry.key}',
        botId: botId,
        author: MessageAuthor.user,
        text: entry.value,
        createdAt: created,
        status: MessageStatus.delivered,
      ),
  ];
  final decisions = <ProjectDecision>[
    ProjectDecision(
      id: 'decision-a',
      projectId: projectId,
      botId: botId,
      messageId: 'msg-a',
      text: 'alpha 唯一依据',
      createdAt: created,
      revoked: true,
    ),
    ProjectDecision(
      id: 'decision-b',
      projectId: projectId,
      botId: botId,
      messageId: 'msg-b',
      text: 'beta 唯一依据',
      createdAt: created.add(const Duration(minutes: 1)),
      replacesId: 'decision-a',
      revoked: true,
    ),
    ProjectDecision(
      id: 'decision-c',
      projectId: projectId,
      botId: botId,
      messageId: 'msg-c',
      text: 'gamma 唯一依据',
      createdAt: created.add(const Duration(minutes: 2)),
      replacesId: 'decision-b',
    ),
    ProjectDecision(
      id: 'decision-d',
      projectId: projectId,
      botId: botId,
      messageId: 'msg-d',
      text: 'delta 唯一依据',
      createdAt: created.add(const Duration(minutes: 3)),
      revoked: true,
    ),
  ];

  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('project', project.id, project.toJson());
    store.put('bot', bot.id, bot.toJson());
    for (final message in messages) {
      store.put(
        'message',
        message.id,
        message.toJson(),
        ownerId: message.botId,
        searchText: message.text,
      );
    }
    for (final decision in decisions) {
      store.put(
        'decision',
        decision.id,
        decision.toJson(),
        ownerId: decision.projectId,
        searchText: decision.text,
      );
    }
  } finally {
    store.close();
  }

  return WorkspaceController.open(
    data,
    startRuntime: (_) async => throw StateError('No runtime in decision audit'),
  );
}

void main() {
  testWidgets('corrected and explicitly revoked decisions keep distinct history labels',
      (tester) async {
    final (data, host) = (await tester.runAsync(() async {
      final data = await Directory.systemTemp.createTemp('decision-history-');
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

    final decisions = {
      for (final decision in host.decisions('website')) decision.id: decision,
    };
    expect(decisions['decision-a']!.revoked, isTrue);
    expect(decisions['decision-b']!.replacesId, 'decision-a');
    expect(decisions['decision-b']!.revoked, isTrue);
    expect(decisions['decision-c']!.replacesId, 'decision-b');
    expect(decisions['decision-c']!.revoked, isFalse);
    expect(decisions['decision-d']!.replacesId, isNull);
    expect(decisions['decision-d']!.revoked, isTrue);

    await tester.pumpWidget(
      MaterialApp(
        theme: ThemeData(
          platform: TargetPlatform.windows,
          splashFactory: InkRipple.splashFactory,
        ),
        home: Workspace(controller: host, onSettings: () {}),
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('项目决定 · 已更正'), findsNWidgets(2));
    expect(find.text('项目决定 · 已撤销'), findsOneWidget);
    expect(find.text('已记为项目决定'), findsOneWidget);

    // Search uses full-project lineage: a query unique to the old decision
    // finds A and labels it corrected, not revoked like a standalone revoke.
    await tester.tap(find.byTooltip('搜索消息和决定').hitTestable());
    await tester.pumpAndSettle();
    await tester.enterText(
      find.widgetWithText(TextField, '搜索消息与项目决定'),
      'alpha',
    );
    await tester.pumpAndSettle();

    final oldHit = find.byKey(const ValueKey<String>('decision:decision-a'));
    expect(oldHit, findsOneWidget);
    expect(
      find.descendant(
        of: oldHit,
        matching: find.text('项目决定 · website 项目 · 已更正'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(of: oldHit, matching: find.textContaining('已撤销')),
      findsNothing,
    );
    expect(find.byKey(const ValueKey<String>('decision:decision-b')), findsNothing);
    expect(find.byKey(const ValueKey<String>('decision:decision-c')), findsNothing);
  });
}
