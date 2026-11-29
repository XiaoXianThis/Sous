import 'dart:async';

import 'package:bot_workspace/ui/delivery_review.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

Finder _row(String path, String kindLabel) => find.byWidgetPredicate((widget) {
      if (widget is! ListTile) return false;
      final title = widget.title;
      final subtitle = widget.subtitle;
      return title is Text &&
          title.data == path &&
          subtitle is Text &&
          subtitle.data == kindLabel;
    });

Future<void> _tap(WidgetTester tester, Finder finder) async {
  await tester.ensureVisible(finder);
  await tester.pump();
  await tester.tap(finder);
  await tester.pump();
}

Widget _review({
  required List<DeliveryChangeView> changes,
  required Future<String> Function(DeliveryChangeView) onDiff,
}) =>
    MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Scaffold(
        body: DeliveryReview(
          title: '交付成果检查',
          changes: changes,
          validation: const <String>['独立副本中验证通过'],
          onDiff: onDiff,
        ),
      ),
    );

void main() {
  testWidgets('add and delete rows sharing a path are distinct and request distinct diffs',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(900, 760));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final requested = <DeliveryChangeView>[];

    await tester.pumpWidget(
      _review(
        changes: const <DeliveryChangeView>[
          DeliveryChangeView(path: 'docs/readme.md', kind: 'added'),
          DeliveryChangeView(path: 'docs/readme.md', kind: 'deleted'),
        ],
        onDiff: (change) async {
          requested.add(change);
          return 'diff for ${change.kind}';
        },
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('docs/readme.md'), findsNWidgets(2));
    expect(_row('docs/readme.md', '新增'), findsOneWidget);
    expect(_row('docs/readme.md', '删除'), findsOneWidget);
    expect(requested.map((change) => change.kind), <String>['added']);
    expect(find.text('diff for added'), findsOneWidget);

    await _tap(tester, _row('docs/readme.md', '删除'));
    await tester.pumpAndSettle();

    expect(requested.map((change) => change.kind), <String>['added', 'deleted']);
    expect(find.text('diff for deleted'), findsOneWidget);
    expect(find.text('diff for added'), findsNothing);
    expect(find.textContaining('docs/readme.md · 删除'), findsOneWidget);
  });

  testWidgets('a late diff for a previously selected row is discarded',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(900, 760));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final addedDiff = Completer<String>();
    final deletedDiff = Completer<String>();

    await tester.pumpWidget(
      _review(
        changes: const <DeliveryChangeView>[
          DeliveryChangeView(path: 'docs/readme.md', kind: 'added'),
          DeliveryChangeView(path: 'docs/readme.md', kind: 'deleted'),
        ],
        onDiff: (change) => change.kind == 'added'
            ? addedDiff.future
            : deletedDiff.future,
      ),
    );
    await tester.pump();

    await _tap(tester, _row('docs/readme.md', '删除'));
    deletedDiff.complete('fresh deleted diff');
    await tester.pumpAndSettle();
    expect(find.text('fresh deleted diff'), findsOneWidget);

    addedDiff.complete('stale added diff');
    await tester.pump();
    expect(find.text('stale added diff'), findsNothing);
    expect(find.text('fresh deleted diff'), findsOneWidget);
    expect(find.textContaining('差异加载失败'), findsNothing);
  });
}
