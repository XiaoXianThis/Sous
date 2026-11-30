import 'package:bot_workspace/ui/item_cards.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  testWidgets('ItemCard keeps opening the item separate from quoting it', (tester) async {
    var opens = 0;
    var quotes = 0;
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ItemCard(
            title: '查看灰度方案',
            summary: '测试组已完成，发布组在等你。',
            status: '待查看',
            onOpen: () => opens++,
            onQuote: () => quotes++,
          ),
        ),
      ),
    );

    expect(find.text('查看灰度方案'), findsOneWidget);
    expect(find.text('测试组已完成，发布组在等你。'), findsOneWidget);
    expect(find.byKey(ItemCard.statusKey), findsOneWidget);

    await tester.tap(find.byKey(ItemCard.quoteKey));
    await tester.pump();
    expect(quotes, 1);
    expect(opens, 0);

    await tester.tap(find.byKey(ItemCard.openKey));
    await tester.pump();
    expect(opens, 1);
    expect(quotes, 1);
  });

  testWidgets('ConfirmationCard inspect and check stay inline without confirming or opening a dialog',
      (tester) async {
    final calls = <String>[];
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ConfirmationCard(
            title: '交付成果待确认',
            summary: '改动已在独立副本验证，尚未写回原目录。',
            details: const <String>['新增 2 个文件', '修改 1 个文件'],
            status: '未应用',
            confirmLabel: '应用成果',
            cancelLabel: '暂不应用',
            onConfirm: () => calls.add('confirm'),
            onCancel: () => calls.add('cancel'),
            onInspect: () => calls.add('inspect'),
            onCheck: () => calls.add('check'),
            checkLabel: '查应用进度',
          ),
        ),
      ),
    );

    expect(find.text('新增 2 个文件'), findsOneWidget);
    expect(find.byKey(ConfirmationCard.inspectKey), findsOneWidget);
    expect(find.byKey(ConfirmationCard.confirmKey), findsOneWidget);
    expect(find.byKey(ConfirmationCard.cancelKey), findsOneWidget);
    expect(find.text('查看变更'), findsOneWidget);
    expect(find.text('查应用进度'), findsOneWidget);
    expect(find.byKey(ConfirmationCard.checkKey), findsOneWidget);

    await tester.tap(find.byKey(ConfirmationCard.inspectKey));
    await tester.pump();
    expect(calls, <String>['inspect']);
    expect(find.byType(Dialog), findsNothing);
    expect(find.text('应用成果'), findsOneWidget);

    await tester.tap(find.byKey(ConfirmationCard.checkKey));
    await tester.pump();
    expect(calls, <String>['inspect', 'check']);
    expect(find.byType(Dialog), findsNothing);

    await tester.tap(find.byKey(ConfirmationCard.confirmKey));
    await tester.pump();
    expect(calls, <String>['inspect', 'check', 'confirm']);

    await tester.tap(find.byKey(ConfirmationCard.cancelKey));
    await tester.pump();
    expect(calls, <String>['inspect', 'check', 'confirm', 'cancel']);
    expect(find.byType(Dialog), findsNothing);
  });

  testWidgets('ConfirmationCard defaults the check label and keeps check separate from confirm',
      (tester) async {
    final calls = <String>[];
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ConfirmationCard(
            title: '交付成果待确认',
            summary: '改动已在独立副本验证，尚未写回原目录。',
            onInspect: () => calls.add('inspect'),
            onCheck: () => calls.add('check'),
          ),
        ),
      ),
    );

    expect(find.text('查看变更'), findsOneWidget);
    expect(find.text('核对应用进度'), findsOneWidget);
    expect(find.byKey(ConfirmationCard.checkKey), findsOneWidget);
    expect(
      find.ancestor(
        of: find.byKey(ConfirmationCard.checkKey),
        matching: find.byType(Wrap),
      ),
      findsOneWidget,
    );

    await tester.tap(find.byKey(ConfirmationCard.checkKey));
    await tester.pump();
    expect(calls, <String>['check']);
    expect(find.byKey(ConfirmationCard.confirmKey), findsNothing);
  });

  testWidgets('ConfirmationCard omits read-only actions when callbacks are absent',
      (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ConfirmationCard(
            title: '交付成果待确认',
            summary: '改动已在独立副本验证，尚未写回原目录。',
          ),
        ),
      ),
    );

    expect(find.text('查看变更'), findsNothing);
    expect(find.text('核对应用进度'), findsNothing);
    expect(find.byKey(ConfirmationCard.inspectKey), findsNothing);
    expect(find.byKey(ConfirmationCard.checkKey), findsNothing);
    expect(find.byKey(ConfirmationCard.confirmKey), findsNothing);
    expect(find.byKey(ConfirmationCard.cancelKey), findsNothing);
  });

  testWidgets('ConfirmationCard omits an empty summary and its spacing', (tester) async {
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ConfirmationCard(
            title: '成果交付',
            summary: '',
            onConfirm: () {},
            onCancel: () {},
          ),
        ),
      ),
    );

    expect(find.text('成果交付'), findsOneWidget);
    // 只有标题与两个操作文字，摘要文本与其间距都没有渲染。
    expect(find.byType(Text), findsNWidgets(3));
    expect(find.byKey(ConfirmationCard.confirmKey), findsOneWidget);
    expect(find.byKey(ConfirmationCard.cancelKey), findsOneWidget);
  });
}
