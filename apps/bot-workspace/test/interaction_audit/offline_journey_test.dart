import 'dart:async';
import 'dart:io';
import 'dart:ui' show PointerDeviceKind;

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:bot_workspace/ui/chat_timeline.dart';
import 'package:bot_workspace/ui/message_tile.dart';
import 'package:bot_workspace/ui/search_panel.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

// Requirements 28, 29, 31 and 32: one interaction journey through the real
// Workspace widget, backed by a real controller and SQLite record store.
// The only fixture is an isolated launcher that always fails; every observed
// action below goes through public UI (tap, text entry and keyboard).
Future<void> _dispatchAndWait(
  WidgetTester tester,
  WorkspaceController host,
  bool Function() ready, {
  required Future<void> Function() gesture,
  required String reason,
}) async {
  final reached = await tester.runAsync(() async {
    final completer = Completer<bool>();
    void listener() {
      if (!completer.isCompleted && ready()) completer.complete(true);
    }

    host.addListener(listener);
    try {
      await gesture();
      listener();
      return await completer.future.timeout(const Duration(seconds: 2));
    } on TimeoutException {
      return false;
    } finally {
      host.removeListener(listener);
    }
  });
  expect(reached, isTrue, reason: reason);
  await tester.pump();
}

void main() {
  testWidgets(
    'offline send, retry on the original bubble, quote and local search jump '
    'stay one bounded conversation',
    (tester) async {
      var launches = 0;
      final (data, host) = (await tester.runAsync(() async {
        final data = await Directory.systemTemp.createTemp('offline-journey-');
        try {
          final host = await WorkspaceController.open(
            data,
            startRuntime: (_) async {
              launches++;
              throw const OmpRpcException(
                type: 'transport',
                code: 'start_failed',
                delivery: OmpRpcDelivery.definitelyNotSent,
                message: 'Runtime unavailable',
              );
            },
          );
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
      expect(host.bots.single.id, 'supervisor');

      final input = find.byKey(const Key('composer-input'));
      const original = '    原始消息 NEEDLE\n';

      // 28: the composer still sends while the launcher is down.
      await tester.tap(input);
      await tester.enterText(input, original);
      await tester.pump();
      await _dispatchAndWait(
        tester,
        host,
        () => host.messages('supervisor').length == 1 &&
            host.messages('supervisor').single.status == MessageStatus.failed,
        gesture: () => tester.tap(find.byTooltip('发送').hitTestable()),
        reason: 'offline send never reached a definite failed state',
      );
      expect(host.runtimeDisconnected('supervisor'), isTrue);
      expect(find.text('与运行时断开连接。仍可输入和发送。'), findsOneWidget);
      expect(find.text(original), findsOneWidget);
      expect(find.text('未送达'), findsOneWidget);
      expect(find.byKey(MessageTile.retryKey), findsOneWidget);
      final messageId = host.messages('supervisor').single.id;
      expect(launches, 1);

      // 29: retry from the original bubble reuses its identity and position.
      await _dispatchAndWait(
        tester,
        host,
        () => host.messages('supervisor').single.status == MessageStatus.failed &&
            launches == 2,
        gesture: () => tester.tap(find.byTooltip('重发').hitTestable()),
        reason: 'bubble retry never re-ran the launcher',
      );
      expect(host.messages('supervisor').map((message) => message.id), [
        messageId,
      ]);
      expect(find.text(original), findsOneWidget);
      expect(find.byKey(MessageTile.retryKey), findsOneWidget);
      expect(find.text('与运行时断开连接。仍可输入和发送。'), findsOneWidget);

      // 33: quote the original bubble and send the follow-up with Enter.
      final mouse = await tester.createGesture(kind: PointerDeviceKind.mouse);
      await mouse.addPointer(location: tester.getCenter(find.text(original)));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(MessageTile.quoteKey).hitTestable());
      await mouse.removePointer();
      await tester.pumpAndSettle();
      expect(find.byKey(const Key('composer-reference')), findsOneWidget);
      expect(find.text('引用：你：${original.trim()}'), findsOneWidget);
      await tester.tap(input);
      await tester.enterText(input, '引用补充：继续 NEEDLE');
      await tester.pump();
      await _dispatchAndWait(
        tester,
        host,
        () => host.messages('supervisor').length == 2 &&
            host.messages('supervisor').last.status == MessageStatus.failed,
        gesture: () => tester.sendKeyEvent(LogicalKeyboardKey.enter),
        reason: 'keyboard send of the quoted follow-up never landed',
      );
      final quoted = host.messages('supervisor').last;
      expect(quoted.id, isNot(messageId));
      expect(quoted.replyToMessageId, messageId);
      expect(find.text('引用：${original.trim()}'), findsOneWidget);
      expect(find.text('引用：你：${original.trim()}'), findsNothing);
      expect(host.runtimeDisconnected('supervisor'), isTrue);

      // 32 + 31: local search finds both bubbles and opens the original by id.
      await tester.tap(find.byTooltip('搜索消息和决定').hitTestable());
      await tester.pumpAndSettle();
      await tester.enterText(
        find.widgetWithText(TextField, '搜索消息与项目决定'),
        'NEEDLE',
      );
      await tester.pumpAndSettle();
      final originalHit = find.widgetWithText(ListTile, original);
      expect(originalHit, findsOneWidget);
      expect(
        find.widgetWithText(ListTile, '引用补充：继续 NEEDLE'),
        findsOneWidget,
      );
      final before = tester.widget<ChatTimeline>(find.byType(ChatTimeline));
      await tester.tap(originalHit.hitTestable());
      await tester.pumpAndSettle();
      expect(find.byType(SearchPanel), findsNothing);
      final after = tester.widget<ChatTimeline>(find.byType(ChatTimeline));
      expect(after.targetId, messageId);
      expect(after.navigation, greaterThan(before.navigation));

      expect(tester.takeException(), isNull);
      await tester.pumpWidget(const SizedBox.shrink());
    },
  );
}
