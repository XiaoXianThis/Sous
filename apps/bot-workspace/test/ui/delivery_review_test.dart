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

Widget _recoveryHost({
  required List<String> remainingPaths,
  required List<String> conflictingPaths,
  required List<String> appliedPaths,
  required bool canContinue,
  required bool isApplied,
  required bool isPending,
}) =>
    MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Scaffold(
        body: Builder(
          builder: (context) => Center(
            child: ElevatedButton(
              onPressed: () => showDeliveryRecoveryDialog(
                context: context,
                remainingPaths: remainingPaths,
                conflictingPaths: conflictingPaths,
                appliedPaths: appliedPaths,
                canContinue: canContinue,
                isApplied: isApplied,
                isPending: isPending,
              ),
              child: const Text('查看核对结果'),
            ),
          ),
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

  testWidgets('recovery dialog separates exact paths and offers no continuation action',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(360, 380));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_recoveryHost(
      remainingPaths: const <String>[
        'lib/ui/remaining_one.dart',
        'lib/ui/remaining_two.dart',
        'assets/remaining_three.txt',
      ],
      conflictingPaths: const <String>['docs/conflict.md'],
      appliedPaths: const <String>['README.md', 'pubspec.yaml'],
      canContinue: false,
      isApplied: false,
      isPending: false,
    ));
    await tester.pumpAndSettle();
    await _tap(tester, find.text('查看核对结果'));
    await tester.pumpAndSettle();

    final remaining = find.byKey(const ValueKey<String>('delivery_recovery_remaining'));
    final conflicting = find.byKey(const ValueKey<String>('delivery_recovery_conflicting'));
    final applied = find.byKey(const ValueKey<String>('delivery_recovery_applied'));
    expect(find.text('剩余变更 (3)'), findsOneWidget);
    expect(find.text('冲突路径 (1)'), findsOneWidget);
    expect(find.text('已应用 (2)'), findsOneWidget);
    expect(
      find.descendant(of: remaining, matching: find.text('lib/ui/remaining_one.dart')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: remaining, matching: find.text('lib/ui/remaining_two.dart')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: conflicting, matching: find.text('docs/conflict.md')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: applied, matching: find.text('README.md')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: applied, matching: find.text('pubspec.yaml')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: conflicting, matching: find.text('lib/ui/remaining_one.dart')),
      findsNothing,
    );
    expect(find.textContaining('无法继续应用'), findsOneWidget);
    expect(find.textContaining('基线缺失'), findsOneWidget);
    expect(find.text('确认继续应用剩余变更'), findsNothing);
    expect(find.text('确认应用到项目'), findsNothing);
    expect(find.text('核对应用进度'), findsNothing);
    expect(
      find.descendant(of: find.byType(Dialog), matching: find.byType(TextButton)),
      findsNothing,
    );

    // The narrow window cannot fit every row, but the last path stays reachable.
    final scrollKey = const ValueKey<String>('delivery_recovery_scroll');
    expect(find.byKey(scrollKey), findsOneWidget);
    final viewport = tester.getRect(find.byKey(scrollKey));
    final lastPath = find.text('pubspec.yaml');
    expect(tester.getRect(lastPath).bottom, greaterThan(viewport.bottom));
    await tester.ensureVisible(lastPath);
    await tester.pumpAndSettle();
    final visiblePath = tester.getRect(lastPath);
    expect(visiblePath.top, greaterThanOrEqualTo(viewport.top));
    expect(visiblePath.bottom, lessThanOrEqualTo(viewport.bottom));
    expect(tester.takeException(), isNull);
  });

  testWidgets('a fully applied recovery never claims the baseline is unreliable',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(360, 420));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_recoveryHost(
      remainingPaths: const <String>[],
      conflictingPaths: const <String>[],
      appliedPaths: const <String>['a', 'b'],
      canContinue: false,
      isApplied: true,
      isPending: false,
    ));
    await tester.pumpAndSettle();
    await _tap(tester, find.text('查看核对结果'));
    await tester.pumpAndSettle();

    expect(find.text('交付应用结果'), findsOneWidget);
    expect(find.textContaining('已核对：成果已全部应用'), findsOneWidget);
    expect(find.text('没有剩余变更'), findsOneWidget);
    expect(find.text('尚未确认有冲突路径'), findsOneWidget);
    expect(find.textContaining('无法继续应用'), findsNothing);
    expect(find.text('确认继续应用剩余变更'), findsNothing);
    expect(find.text('确认应用到项目'), findsNothing);
    expect(tester.takeException(), isNull);
  });

  testWidgets('pending check states a safe fact; empty evidence does not claim nothing remains',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(360, 420));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    await tester.pumpWidget(_recoveryHost(
      remainingPaths: const <String>[],
      conflictingPaths: const <String>[],
      appliedPaths: const <String>[],
      canContinue: false,
      isApplied: false,
      isPending: true,
    ));
    await tester.pumpAndSettle();
    await _tap(tester, find.text('查看核对结果'));
    await tester.pumpAndSettle();

    expect(
      find.textContaining('已核对：尚未应用，可回到原对话确认应用。'),
      findsOneWidget,
    );
    expect(find.textContaining('无法继续应用'), findsNothing);
    expect(find.text('尚未确认有剩余变更'), findsOneWidget);
    expect(find.text('尚未确认有冲突路径'), findsOneWidget);
    expect(find.text('确认继续应用剩余变更'), findsNothing);
    expect(find.text('确认应用到项目'), findsNothing);
    expect(tester.takeException(), isNull);
  });
}
