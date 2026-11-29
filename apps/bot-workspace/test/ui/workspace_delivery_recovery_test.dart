import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_delivery.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/ui/item_cards.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

const String _itemId = 'recover';
const String _botId = 'supervisor';

Future<void> _tap(WidgetTester tester, Finder finder) async {
  await tester.ensureVisible(finder);
  await tester.pump();
  await tester.runAsync(() => tester.tap(finder));
  await tester.pump();
}

/// Waits for the real filesystem futures started by a UI callback to settle.
Future<void> _pumpUntil(WidgetTester tester, Finder finder) async {
  for (var i = 0; i < 25 && finder.evaluate().isEmpty; i++) {
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 20)),
    );
    await tester.pump();
  }
  await tester.pumpAndSettle();
}

/// Freezes a two-path delivery, then simulates a crash after the first
/// durable write: `a` is applied, `b` still has its original content.
Future<({
  WorkspaceController controller,
  File applied,
  File journal,
  File remaining,
})> _interruptedFixture(Directory root) async {
  final data = await Directory(p.join(root.path, 'data')).create();
  final project = await Directory(p.join(root.path, 'project')).create();
  final applied = File(p.join(project.path, 'a'));
  final remaining = File(p.join(project.path, 'b'));
  await applied.writeAsString('old a');
  await remaining.writeAsString('old b');

  final bridge = WorkspaceDelivery(data);
  final copy = await bridge.createCopy(_itemId, project.path);
  await File(p.join(copy.path, 'a')).writeAsString('new a');
  await File(p.join(copy.path, 'b')).writeAsString('new b');
  const work = WorkItem(
    id: _itemId,
    title: '恢复核对',
    originBotId: _botId,
    ownerBotId: _botId,
    projectId: 'project',
    status: WorkStatus.running,
    authorization: WorkAuthorization.implementation,
  );
  final delivery = await bridge.stage(
    work,
    summary: '恢复的两项变更',
    verification: const <String>['独立副本中验证通过'],
  );
  final journal = File(p.join(copy.parent.path, 'application.json'));
  await journal.writeAsString(
    jsonEncode(<String, Object?>{
      'completed': 1,
      'inFlight': false,
      'finished': false,
    }),
    flush: true,
  );
  await applied.writeAsString('new a');

  final projectRecord = Project(
    id: 'project',
    name: '恢复项目',
    path: project.path,
  );
  const bot = Bot(
    id: _botId,
    name: '主管',
    persona: '统筹项目',
    projectId: 'project',
  );
  final storedItem = work.copyWith(copyPath: copy.path);
  final message = ChatMessage(
    id: 'msg-$_itemId',
    botId: _botId,
    author: MessageAuthor.system,
    text: delivery.summary,
    createdAt: DateTime.utc(2026, 1, 1),
    status: MessageStatus.delivered,
    itemId: work.id,
    deliveryId: delivery.id,
  );
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('project', projectRecord.id, projectRecord.toJson());
    store.put('bot', bot.id, bot.toJson());
    store.put('item', storedItem.id, storedItem.toJson());
    store.put(
      'delivery',
      delivery.id,
      delivery.copyWith(status: DeliveryStatus.applying).toJson(),
    );
    store.put(
      'message',
      message.id,
      message.toJson(),
      ownerId: _botId,
      searchText: message.text,
    );
  } finally {
    store.close();
  }

  final controller = await WorkspaceController.open(
    data,
    startRuntime: (_) async => throw StateError('恢复核对不得启动 OMP'),
  );
  return (
    controller: controller,
    applied: applied,
    journal: journal,
    remaining: remaining,
  );
}

/// A delivery card with no private application data at all: inspection can
/// only report that nothing is known about the project.
Future<WorkspaceController> _unknownFixture(Directory root) async {
  const id = 'unknown';
  final data = await Directory(p.join(root.path, 'data')).create();
  await Directory(p.join(root.path, 'project')).create();
  const item = WorkItem(
    id: id,
    title: '无法核对的交付',
    originBotId: _botId,
    ownerBotId: _botId,
    projectId: 'project',
    status: WorkStatus.completed,
    authorization: WorkAuthorization.implementation,
  );
  const delivery = Delivery(
    id: id,
    itemId: id,
    summary: '无法核对的应用',
    verification: <String>['独立副本中验证通过'],
    changes: <DeliveryChange>[
      DeliveryChange(path: 'a', kind: ChangeKind.modified),
    ],
    status: DeliveryStatus.uncertain,
  );
  final message = ChatMessage(
    id: 'msg-$id',
    botId: _botId,
    author: MessageAuthor.system,
    text: delivery.summary,
    createdAt: DateTime.utc(2026, 1, 1),
    status: MessageStatus.delivered,
    itemId: id,
    deliveryId: id,
  );
  const project = Project(id: 'project', name: '恢复项目', path: '.');
  const bot = Bot(
    id: _botId,
    name: '主管',
    persona: '统筹项目',
    projectId: 'project',
  );
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('project', project.id, project.toJson());
    store.put('bot', bot.id, bot.toJson());
    store.put('item', item.id, item.toJson());
    store.put('delivery', delivery.id, delivery.toJson());
    store.put(
      'message',
      message.id,
      message.toJson(),
      ownerId: _botId,
      searchText: message.text,
    );
  } finally {
    store.close();
  }
  return WorkspaceController.open(
    data,
    startRuntime: (_) async => throw StateError('恢复核对不得启动 OMP'),
  );
}

Widget _host(WorkspaceController controller) => MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Workspace(controller: controller, onSettings: () {}),
    );

void main() {
  testWidgets('check is read-only first; only the explicit confirm writes remaining paths',
      (tester) async {
    final root = Directory.systemTemp.createTempSync('recovery-ui-');
    addTearDown(() => root.delete(recursive: true));
    final fixture = (await tester.runAsync(() => _interruptedFixture(root)))!;
    final host = fixture.controller;
    addTearDown(host.close);
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    final journalBefore = fixture.journal.readAsStringSync();
    final appliedMtime = fixture.applied.lastModifiedSync();
    await tester.pumpWidget(_host(host));
    await tester.pumpAndSettle();

    expect(host.deliveries(_itemId).single.status, DeliveryStatus.uncertain);
    expect(find.byKey(ConfirmationCard.confirmKey), findsNothing);
    expect(find.byKey(ConfirmationCard.checkKey), findsOneWidget);
    expect(fixture.remaining.readAsStringSync(), 'old b');
    expect(fixture.journal.readAsStringSync(), journalBefore);

    await _tap(tester, find.byKey(ConfirmationCard.checkKey));
    await _pumpUntil(tester, find.byType(Dialog));

    final dialog = find.byType(Dialog);
    expect(
      find.descendant(of: dialog, matching: find.textContaining('剩余变更 (1)')),
      findsOneWidget,
    );
    expect(find.descendant(of: dialog, matching: find.text('b')), findsOneWidget);
    expect(
      find.descendant(of: dialog, matching: find.textContaining('已应用 (1)')),
      findsOneWidget,
    );
    expect(find.descendant(of: dialog, matching: find.text('a')), findsOneWidget);
    expect(
      find.descendant(
        of: dialog,
        matching: find.text('确认继续应用剩余变更'),
      ),
      findsNothing,
    );
    expect(
      find.descendant(of: dialog, matching: find.text('确认应用到项目')),
      findsNothing,
    );
    expect(
      find.descendant(of: dialog, matching: find.byKey(ConfirmationCard.confirmKey)),
      findsNothing,
    );
    expect(fixture.remaining.readAsStringSync(), 'old b');
    expect(fixture.journal.readAsStringSync(), journalBefore);

    await _tap(
      tester,
      find.descendant(of: find.byType(Dialog), matching: find.byTooltip('关闭')),
    );
    await tester.pumpAndSettle();
    expect(find.byType(Dialog), findsNothing);
    expect(find.byKey(ConfirmationCard.confirmKey), findsOneWidget);
    expect(find.text('确认继续应用剩余变更'), findsOneWidget);

    await _tap(tester, find.byKey(ConfirmationCard.confirmKey));
    await tester.runAsync(() async {
      for (var i = 0; i < 50; i++) {
        if (host.deliveries(_itemId).single.status == DeliveryStatus.applied) break;
        await Future<void>.delayed(const Duration(milliseconds: 20));
      }
    });
    await tester.pumpAndSettle();

    expect(fixture.remaining.readAsStringSync(), 'new b');
    expect(fixture.applied.lastModifiedSync(), appliedMtime);
    expect(host.deliveries(_itemId).single.status, DeliveryStatus.applied);
  });

  testWidgets('missing application data reports unknown and offers no continuation',
      (tester) async {
    final root = Directory.systemTemp.createTempSync('recovery-unknown-');
    addTearDown(() => root.delete(recursive: true));
    final host = (await tester.runAsync(() => _unknownFixture(root)))!;
    addTearDown(host.close);
    await tester.binding.setSurfaceSize(const Size(1200, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(_host(host));
    await tester.pumpAndSettle();
    expect(find.byKey(ConfirmationCard.confirmKey), findsNothing);
    expect(find.byKey(ConfirmationCard.checkKey), findsOneWidget);

    await _tap(tester, find.byKey(ConfirmationCard.checkKey));
    await _pumpUntil(tester, find.byType(Dialog));

    final dialog = find.byType(Dialog);
    expect(
      find.descendant(of: dialog, matching: find.text('剩余变更 (0)')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: dialog, matching: find.text('冲突路径 (0)')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: dialog, matching: find.text('已应用 (0)')),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: dialog,
        matching: find.text('尚未确认有剩余变更'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: dialog,
        matching: find.text('尚未确认有冲突路径'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(of: dialog, matching: find.textContaining('无法继续应用')),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: dialog,
        matching: find.text('确认继续应用剩余变更'),
      ),
      findsNothing,
    );
    expect(
      find.descendant(of: dialog, matching: find.text('确认应用到项目')),
      findsNothing,
    );

    await _tap(
      tester,
      find.descendant(of: find.byType(Dialog), matching: find.byTooltip('关闭')),
    );
    await tester.pumpAndSettle();
    expect(find.byType(Dialog), findsNothing);
    expect(find.byKey(ConfirmationCard.confirmKey), findsNothing);
    expect(host.deliveries('unknown').single.status, DeliveryStatus.uncertain);
  });
}
