import 'dart:ui' show PointerDeviceKind;

import 'package:bot_workspace/ui/message_tile.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

Future<TestGesture> _hoverTile(WidgetTester tester, Finder tile) async {
  final rect = tester.getRect(tile);
  final outside = Offset(rect.left + 1, rect.bottom + 20);
  final gesture = await tester.createGesture(kind: PointerDeviceKind.mouse);
  await gesture.addPointer(location: outside);
  await gesture.moveTo(tester.getCenter(tile));
  await tester.pump();
  return gesture;
}

double _minorActionsOpacity(WidgetTester tester) =>
    tester.widget<Opacity>(find.byKey(MessageTile.minorActionsKey)).opacity;

void main() {
  testWidgets('MessageTile shows retry only where the caller supplied an explicit retry action',
      (tester) async {
    var retries = 0;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Column(
            children: <Widget>[
              MessageTile(
                text: '原始问题：请开始交付',
                fromUser: true,
                author: '我',
                status: '未送达',
                onRetry: () => retries++,
              ),
              const MessageTile(
                text: '已生成的部分回复',
                fromUser: false,
                author: '项目总监',
                status: '回复中断',
              ),
            ],
          ),
        ),
      ),
    );

    expect(find.text('原始问题：请开始交付'), findsOneWidget);
    expect(find.text('已生成的部分回复'), findsOneWidget);
    expect(find.text('未送达'), findsOneWidget);
    expect(find.text('回复中断'), findsOneWidget);
    expect(find.byKey(MessageTile.retryKey), findsOneWidget);
    expect(find.byTooltip('重发'), findsOneWidget);
    expect(
      tester.widget<Icon>(
        find.descendant(
          of: find.byKey(MessageTile.retryKey),
          matching: find.byType(Icon),
        ),
      ).color,
      Colors.red,
    );

    await tester.tap(find.byKey(MessageTile.retryKey));
    await tester.pump();
    expect(retries, 1);
    // Retry keeps the original bubble and status instead of appending a copy.
    expect(find.text('原始问题：请开始交付'), findsOneWidget);
    expect(find.byKey(MessageTile.retryKey), findsOneWidget);
    expect(find.byKey(MessageTile.statusKey), findsNWidgets(2));
  });

  testWidgets('MessageTile exposes copy, quote and decision as distinct actions',
      (tester) async {
    final counts = <String, int>{'copy': 0, 'quote': 0, 'decision': 0};
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: MessageTile(
            text: '把这一条记为项目决定',
            fromUser: false,
            author: '项目总监',
            onCopy: () => counts['copy'] = counts['copy']! + 1,
            onQuote: () => counts['quote'] = counts['quote']! + 1,
            onDecision: () => counts['decision'] = counts['decision']! + 1,
          ),
        ),
      ),
    );

    expect(find.byKey(MessageTile.textKey), findsOneWidget);
    expect(find.byKey(MessageTile.retryKey), findsNothing);
    expect(_minorActionsOpacity(tester), 0.0);
    final mouse = await _hoverTile(tester, find.byType(MessageTile));
    expect(_minorActionsOpacity(tester), 1.0);

    for (final entry in <MapEntry<String, Key>>[
      MapEntry<String, Key>('copy', MessageTile.copyKey),
      MapEntry<String, Key>('quote', MessageTile.quoteKey),
      MapEntry<String, Key>('decision', MessageTile.decisionKey),
    ]) {
      await tester.tap(find.byKey(entry.value));
      await tester.pump();
      expect(counts[entry.key], 1);
    }
    await mouse.removePointer();
  });

  testWidgets('MessageTile keeps the approved type scale and leaves Bot text unbubbled',
      (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Column(
            children: const <Widget>[
              MessageTile(
                text: '原始问题：请开始交付',
                fromUser: true,
                author: '你',
                status: '未送达',
              ),
              MessageTile(
                text: '测试组已完成，发布组在等你。',
                fromUser: false,
                author: '项目总监',
              ),
            ],
          ),
        ),
      ),
    );

    final body = tester.widget<SelectableText>(
      find.byKey(MessageTile.textKey).first,
    );
    expect(body.data, '原始问题：请开始交付');
    expect(body.style?.fontSize, 14);
    expect(body.style?.height, closeTo(22 / 14, 0.0001));
    expect(body.style?.fontWeight, FontWeight.w400);

    final author = tester.widget<Text>(find.text('项目总监'));
    expect(author.style?.fontSize, 15);
    expect(author.style?.height, closeTo(22 / 15, 0.0001));
    expect(author.style?.fontWeight, FontWeight.w600);
    expect(find.byIcon(Icons.send_outlined), findsOneWidget);

    final status = tester.widget<Text>(find.byKey(MessageTile.statusKey));
    expect(status.style?.fontSize, 12);
    expect(status.style?.height, closeTo(18 / 12, 0.0001));

    // Bot text keeps its exact words with no bubble surround; the user's
    // message keeps the subtle tint.
    expect(find.text('测试组已完成，发布组在等你。'), findsOneWidget);
    final bubbles = find.byKey(MessageTile.bubbleKey).evaluate().toList();
    final userBubble = bubbles.first.widget as Container;
    final botBubble = bubbles.last.widget as Container;
    expect(userBubble.decoration, isA<BoxDecoration>());
    expect(botBubble.decoration, isNull);
    expect(botBubble.padding, EdgeInsets.zero);
  });

  testWidgets('MessageTile uses a supplied author avatar and honors showAuthor',
      (tester) async {
    const avatarKey = Key('bot-avatar');
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Column(
            children: <Widget>[
              MessageTile(
                text: '带有头像的回复',
                fromUser: false,
                author: '项目总监',
                authorAvatar: const Icon(Icons.face, key: avatarKey),
              ),
              const MessageTile(
                text: '隐藏身份的回复',
                fromUser: false,
                author: '工作台',
                showAuthor: false,
              ),
              const MessageTile(
                text: '用户自己的消息',
                fromUser: true,
                author: '你',
                showAuthor: true,
              ),
            ],
          ),
        ),
      ),
    );

    expect(find.byKey(avatarKey), findsOneWidget);
    expect(find.text('项目总监'), findsOneWidget);
    expect(find.byIcon(Icons.send_outlined), findsNothing);
    expect(find.text('工作台'), findsNothing);
    expect(find.text('你'), findsNothing);
    expect(find.text('带有头像的回复'), findsOneWidget);
    expect(find.text('隐藏身份的回复'), findsOneWidget);
    expect(find.text('用户自己的消息'), findsOneWidget);
  });

  testWidgets('MessageTile hides minor actions until hover without shifting layout',
      (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Center(
            child: SizedBox(
              width: 400,
              child: MessageTile(
                text: '把这一条记为项目决定',
                fromUser: false,
                author: '项目总监',
                onCopy: () {},
                onQuote: () {},
                onDecision: () {},
              ),
            ),
          ),
        ),
      ),
    );

    expect(_minorActionsOpacity(tester), 0.0);
    expect(
      tester.widget<SelectableText>(find.byKey(MessageTile.textKey)).contextMenuBuilder,
      isNotNull,
    );
    final tile = find.byType(MessageTile);
    final rect = tester.getRect(tile);
    final beforeSize = tester.getSize(tile);
    final beforeActions = tester.getRect(find.byKey(MessageTile.copyKey));

    final mouse = await _hoverTile(tester, tile);
    expect(_minorActionsOpacity(tester), 1.0);
    expect(tester.getSize(tile), beforeSize);
    expect(tester.getRect(find.byKey(MessageTile.copyKey)), beforeActions);
    expect(
      tester.widget<Opacity>(find.byKey(MessageTile.minorActionsKey)).alwaysIncludeSemantics,
      isTrue,
    );
    expect(find.byTooltip('复制整条消息'), findsOneWidget);

    await mouse.moveTo(Offset(rect.left + 1, rect.bottom + 20));
    await tester.pump();
    expect(_minorActionsOpacity(tester), 0.0);
  });

  testWidgets('MessageTile keyboard focus reveals minor actions and keeps them traversable',
      (tester) async {
    final counts = <String, int>{'copy': 0, 'quote': 0};
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Center(
            child: SizedBox(
              width: 400,
              child: MessageTile(
                text: '把这一条记为项目决定',
                fromUser: false,
                author: '项目总监',
                onCopy: () => counts['copy'] = counts['copy']! + 1,
                onQuote: () => counts['quote'] = counts['quote']! + 1,
              ),
            ),
          ),
        ),
      ),
    );

    expect(_minorActionsOpacity(tester), 0.0);
    FocusManager.instance.primaryFocus?.unfocus();
    await tester.pump();

    await tester.sendKeyEvent(LogicalKeyboardKey.tab);
    await tester.pump();
    expect(_minorActionsOpacity(tester), 1.0);
    await tester.sendKeyEvent(LogicalKeyboardKey.enter);
    await tester.pump();
    expect(counts['copy'], 1);

    await tester.sendKeyEvent(LogicalKeyboardKey.tab);
    await tester.pump();
    expect(_minorActionsOpacity(tester), 1.0);
    await tester.sendKeyEvent(LogicalKeyboardKey.enter);
    await tester.pump();
    expect(counts['quote'], 1);
  });

  testWidgets('MessageTile keeps failed retry visible while minor actions stay hidden',
      (tester) async {
    var retries = 0;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: MessageTile(
            text: '未送达的原始问题',
            fromUser: true,
            author: '你',
            status: '未送达',
            onRetry: () => retries++,
            onCopy: () {},
          ),
        ),
      ),
    );

    expect(_minorActionsOpacity(tester), 0.0);
    expect(find.byKey(MessageTile.retryKey), findsOneWidget);
    await tester.tap(find.byKey(MessageTile.retryKey));
    await tester.pump();
    expect(retries, 1);
  });
}
