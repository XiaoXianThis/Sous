// Independent interaction QA: one real user journey on the selected C layout.
//
// Source: work/specs/bot-workspace/requirements.md lines 25, 28, 34 and the
// selected C design (work/assets/design/bot-workspace/c-team.svg): the left
// rail picks a long-lived bot, the middle column is the private chat, and the
// composer stays an ordinary message box whose send button is always usable.
//
// No native foreground, no synthetic fixtures: a real WorkspaceController
// (SQLite in a temp directory) is mounted in the real Workspace widget. Only
// on-screen user actions are used to type and send the draft.

import 'dart:async';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

void main() {
  late Directory temp;
  late WorkspaceController controller;
  late Bot bot;

  // Real filesystem / SQLite IO stays outside the fake-async zone that
  // testWidgets uses for the widget body.
  setUp(() async {
    temp = await Directory.systemTemp.createTemp('layout-journey-');
    final data = await Directory(p.join(temp.path, 'data')).create();
    controller = await WorkspaceController.open(
      data,
      // No native foreground / real OMP: a failed runtime still persists the
      // user message, which is all this layout journey needs.
      startRuntime: (_) async => throw const OmpRpcException(
        type: 'transport',
        code: 'start_failed',
        delivery: OmpRpcDelivery.definitelyNotSent,
        message: 'Runtime unavailable',
      ),
    );
    bot = controller.bots.single; // 首次打开只有「主管」(requirements.md:27)
  });

  tearDown(() async {
    await controller.close();
    temp.deleteSync(recursive: true);
  });

  testWidgets(
    'compact desktop: a long draft keeps send reachable and sends exactly one message',
    (tester) async {
      // Width < 800 selects the compact C-rail; a short height makes an
      // unbounded draft immediately visible as an unreachable send button.
      const viewport = Size(720, 600);
      tester.view.physicalSize = viewport;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(() {
        tester.view.resetPhysicalSize();
        tester.view.resetDevicePixelRatio();
      });

      final before = controller.messages(bot.id).length;

      await tester.pumpWidget(
        MaterialApp(
          home: Workspace(controller: controller, onSettings: () {}),
        ),
      );
      await tester.pumpAndSettle();

      final input = find.byKey(const Key('composer-input'));
      final send = find.byKey(const Key('composer-send'));
      expect(
        input,
        findsOneWidget,
        reason: '私聊中应有普通消息输入框 (requirements.md:34)',
      );
      expect(
        send,
        findsOneWidget,
        reason: '私聊中应有始终可用的发送按钮 (requirements.md:28,34)',
      );

      // A draft far longer than one visible line; typing through the field is
      // the only way a real user could act on it.
      final draft = List<String>.generate(
        30,
        (i) => '第${i + 1}段：这是一条很长的草稿，用来确认紧凑桌面窗口下输入框可滚动、发送按钮仍然可达。',
      ).join('\n');

      await tester.enterText(input, draft);
      await tester.pump();

      final field = tester.widget<TextField>(input);
      expect(
        field.controller!.text,
        draft,
        reason: '用户键入的长草稿必须完整保留在输入框中',
      );
      expect(
        tester.widget<IconButton>(send).onPressed,
        isNotNull,
        reason: '有草稿时发送必须可用，不能被替换为停止或禁用 (requirements.md:34)',
      );

      // The decisive user-facing property: with the draft this long, send is
      // still inside the visible viewport so it can actually be tapped.
      final sendRect = tester.getRect(send);
      final visibleHeight =
          tester.view.physicalSize.height / tester.view.devicePixelRatio;
      expect(
        sendRect.top,
        greaterThanOrEqualTo(0.0),
        reason: '长草稿把发送按钮挤出了窗口上沿：top=${sendRect.top.toStringAsFixed(0)}',
      );
      expect(
        sendRect.bottom,
        lessThanOrEqualTo(visibleHeight),
        reason: '在 ${viewport.width.toInt()}x${viewport.height.toInt()} 的紧凑窗口中，'
            '长草稿把发送按钮挤出了可视区域（bottom=${sendRect.bottom.toStringAsFixed(0)} '
            '> $visibleHeight），用户点击不到发送。应让草稿在有限高度内滚动并固定发送按钮。',
      );


      // The click triggers real SQLite IO and a failing runtime. Let that real
      // async work settle in a real zone, with a bounded wait for the
      // disconnected notification, before leaving the zone and pumping again.
      await tester.runAsync(() async {
        final settled = Completer<void>();
        void listener() {
          if (!settled.isCompleted && controller.runtimeDisconnected(bot.id)) {
            settled.complete();
          }
        }

        controller.addListener(listener);
        try {
          await tester.tap(send.hitTestable());
          await settled.future.timeout(const Duration(seconds: 2));
        } finally {
          controller.removeListener(listener);
        }
      });
      await tester.pump();

      final sent = controller.messages(bot.id)
          .where((message) => message.text == draft)
          .toList();
      expect(
        sent,
        hasLength(1),
        reason: '点击一次发送应只持久化一条包含完整草稿的用户消息，不得丢失或复制',
      );
      expect(
        controller.messages(bot.id),
        hasLength(before + 1),
        reason: '长草稿发送后会话只应新增这一条消息，不追加副本',
      );
      expect(
        field.controller!.text,
        isEmpty,
        reason: '发送成功后宿主应清空当前私聊草稿',
      );
    },
  );
}
