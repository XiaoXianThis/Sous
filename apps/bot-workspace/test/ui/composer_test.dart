import 'package:bot_workspace/ui/composer.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  testWidgets('Composer Enter sends, Shift+Enter and IME composition do not',
      (tester) async {
    final control = TextEditingController();
    final focus = FocusNode();
    addTearDown(control.dispose);
    addTearDown(focus.dispose);
    var sends = 0;

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Composer(
            control: control,
            focusNode: focus,
            onClearReference: () {},
            onRemoveAttachment: (_) {},
            onBrowse: () {},
            onPasteImage: () async => false,
            onSend: () => sends++,
          ),
        ),
      ),
    );

    await tester.enterText(find.byKey(const Key('composer-input')), '继续发版');
    await tester.tap(find.byKey(const Key('composer-input')));
    await tester.pump();

    await tester.sendKeyDownEvent(LogicalKeyboardKey.enter);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.enter);
    await tester.pump();
    expect(sends, 1);

    await tester.sendKeyDownEvent(LogicalKeyboardKey.shiftLeft);
    await tester.sendKeyDownEvent(LogicalKeyboardKey.enter);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.enter);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.shiftLeft);
    await tester.pump();
    expect(sends, 1);

    control.value = TextEditingValue(
      text: 'ni hao',
      composing: const TextRange(start: 0, end: 6),
    );
    await tester.pump();
    await tester.sendKeyDownEvent(LogicalKeyboardKey.enter);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.enter);
    await tester.pump();
    expect(sends, 1);
    expect(
      tester.widget<IconButton>(find.byKey(const Key('composer-send'))).onPressed,
      isNull,
    );

    control.value = const TextEditingValue(text: 'ni hao');
    await tester.pump();
    await tester.tap(find.byKey(const Key('composer-send')));
    await tester.pump();
    expect(sends, 2);
    // The host owns the draft; the leaf widget never clears it itself.
    expect(control.text, 'ni hao');
  });

  testWidgets('Composer keeps reference/attachment removal and paste/browse as separate intents',
      (tester) async {
    final control = TextEditingController();
    final focus = FocusNode();
    addTearDown(control.dispose);
    addTearDown(focus.dispose);
    final calls = <String>[];

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Composer(
            control: control,
            focusNode: focus,
            reference: '发版 v2.3',
            attachments: const <ComposerAttachment>[
              ComposerAttachment('a1', 'shot.png'),
            ],
            onClearReference: () => calls.add('clear-reference'),
            onRemoveAttachment: (id) => calls.add('remove:$id'),
            onBrowse: () => calls.add('browse'),
            onPasteImage: () async {
              calls.add('paste-image');
              return false;
            },
            onSend: () => calls.add('send'),
          ),
        ),
      ),
    );

    expect(find.text('引用：发版 v2.3'), findsOneWidget);
    expect(find.text('shot.png'), findsOneWidget);
    expect(find.byKey(const Key('composer-send')), findsOneWidget);

    await tester.tap(find.byTooltip('取消引用'));
    await tester.pump();
    expect(calls, <String>['clear-reference']);

    await tester.tap(find.byKey(const Key('composer-remove-attachment-a1')));
    await tester.pump();
    expect(calls.last, 'remove:a1');

    await tester.tap(find.byKey(const Key('composer-browse')));
    await tester.pump();
    expect(calls.last, 'browse');

    await tester.tap(find.byKey(const Key('composer-input')));
    await tester.pump();
    await tester.sendKeyDownEvent(LogicalKeyboardKey.controlLeft);
    await tester.sendKeyDownEvent(LogicalKeyboardKey.keyV);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.keyV);
    await tester.sendKeyUpEvent(LogicalKeyboardKey.controlLeft);
    await tester.pump();
    expect(calls.last, 'paste-image');
  });
}
