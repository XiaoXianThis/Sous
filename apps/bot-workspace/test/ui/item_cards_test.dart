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

  testWidgets('ConfirmationCard inspect is inline and never confirms or opens a dialog',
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
          ),
        ),
      ),
    );

    expect(find.text('新增 2 个文件'), findsOneWidget);
    expect(find.byKey(ConfirmationCard.inspectKey), findsOneWidget);
    expect(find.byKey(ConfirmationCard.confirmKey), findsOneWidget);
    expect(find.byKey(ConfirmationCard.cancelKey), findsOneWidget);

    await tester.tap(find.byKey(ConfirmationCard.inspectKey));
    await tester.pump();
    expect(calls, <String>['inspect']);
    expect(find.byType(Dialog), findsNothing);
    expect(find.text('应用成果'), findsOneWidget);

    await tester.tap(find.byKey(ConfirmationCard.confirmKey));
    await tester.pump();
    expect(calls, <String>['inspect', 'confirm']);

    await tester.tap(find.byKey(ConfirmationCard.cancelKey));
    await tester.pump();
    expect(calls, <String>['inspect', 'confirm', 'cancel']);
    expect(find.byType(Dialog), findsNothing);
  });
}
