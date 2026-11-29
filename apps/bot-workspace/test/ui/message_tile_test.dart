import 'package:bot_workspace/ui/message_tile.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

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
    for (final entry in <MapEntry<String, Key>>[
      MapEntry<String, Key>('copy', MessageTile.copyKey),
      MapEntry<String, Key>('quote', MessageTile.quoteKey),
      MapEntry<String, Key>('decision', MessageTile.decisionKey),
    ]) {
      await tester.tap(find.byKey(entry.value));
      await tester.pump();
      expect(counts[entry.key], 1);
    }
  });
}
