import 'package:bot_workspace/core/workspace_models.dart';
import 'package:bot_workspace/ui/chat_timeline.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

ChatMessage _message(String id) => ChatMessage(
      id: id,
      botId: 'director',
      author: MessageAuthor.bot,
      text: id,
      createdAt: DateTime(2026, 11, 30),
      status: MessageStatus.delivered,
    );

Widget _timeline({
  required List<ChatMessage> messages,
  required ChatReadingPosition reading,
  String? targetId,
  int navigation = 0,
}) =>
    MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Scaffold(
        body: ChatTimeline(
          messages: messages,
          readingPosition: reading,
          targetId: targetId,
          navigation: navigation,
          buildMessage: (context, message) => SizedBox(
            height: 180,
            child: Text('msg-${message.id}'),
          ),
        ),
      ),
    );

void main() {
  testWidgets('a new reading anchor wins over queued automatic follow', (tester) async {
    final reading = ChatReadingPosition();
    final messages = List.generate(8, (index) => _message('m$index'));
    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();
    expect(reading.atEnd, isTrue);

    // The list rebuild still sees the reader at the end, but a navigation
    // update in the same frame publishes an earlier anchor before follow runs.
    tester.binding.addPostFrameCallback((_) {
      reading
        ..atEnd = false
        ..messageId = 'm3'
        ..alignment = 0.06;
    });
    await tester.pumpWidget(_timeline(
      messages: [...messages, _message('m8')], reading: reading,
    ));
    await tester.pumpAndSettle();
    final jump = find.text('查看新内容');
    expect(reading.atEnd, isFalse);
    expect(jump, findsOneWidget);

    await tester.tap(jump);
    await tester.pumpAndSettle();
    expect(reading.atEnd, isTrue);
    expect(find.text('msg-m8').hitTestable(), findsOneWidget);
    expect(jump, findsNothing);
  });

  testWidgets('append still follows when the reader stays at the end', (tester) async {
    final reading = ChatReadingPosition();
    final messages = List.generate(8, (index) => _message('m$index'));
    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();
    expect(reading.atEnd, isTrue);

    await tester.pumpWidget(_timeline(
      messages: [...messages, _message('m8')], reading: reading,
    ));
    await tester.pumpAndSettle();
    expect(reading.atEnd, isTrue);
    expect(find.text('msg-m8').hitTestable(), findsOneWidget);
    expect(find.text('查看新内容'), findsNothing);
  });

  testWidgets('append while reading older messages keeps position and offers a new-content jump',
      (tester) async {
    final reading = ChatReadingPosition()
      ..atEnd = false
      ..messageId = 'm1'
      ..alignment = 0.1;
    final messages = <ChatMessage>[
      _message('m1'),
      _message('m2'),
      _message('m3'),
      _message('m4'),
    ];

    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();
    expect(find.text('查看新内容'), findsNothing);
    final before = tester.getTopLeft(find.text('msg-m1')).dy;

    await tester.pumpWidget(
      _timeline(
        messages: <ChatMessage>[...messages, _message('m5')],
        reading: reading,
      ),
    );
    await tester.pumpAndSettle();

    final after = tester.getTopLeft(find.text('msg-m1')).dy;
    expect((after - before).abs(), lessThan(2));
    expect(find.text('查看新内容'), findsOneWidget);

    await tester.tap(find.text('查看新内容'));
    await tester.pumpAndSettle();
    expect(find.text('查看新内容'), findsNothing);
    expect(find.text('msg-m5'), findsOneWidget);
  });

  testWidgets('explicit navigation follows the stable message id after reordering',
      (tester) async {
    final reading = ChatReadingPosition()
      ..atEnd = false
      ..messageId = 'a';
    final initial = <ChatMessage>[
      _message('a'),
      _message('b'),
      _message('c'),
      _message('d'),
    ];
    await tester.pumpWidget(_timeline(messages: initial, reading: reading));
    await tester.pumpAndSettle();

    // 'b' moves from index 1 to index 3; navigation must follow its id.
    final reordered = <ChatMessage>[
      _message('a'),
      _message('c'),
      _message('d'),
      _message('b'),
    ];
    await tester.pumpWidget(
      _timeline(
        messages: reordered,
        reading: reading,
        targetId: 'b',
        navigation: 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('msg-b'), findsOneWidget);
    final rect = tester.getRect(find.text('msg-b'));
    expect(rect.top, greaterThanOrEqualTo(0));
    expect(rect.bottom, lessThanOrEqualTo(600));
  });

  testWidgets('remount with the same reading position restores the anchor', (tester) async {
    final reading = ChatReadingPosition()
      ..atEnd = false
      ..messageId = 'm2'
      ..alignment = 0.1;
    final messages = <ChatMessage>[
      _message('m1'),
      _message('m2'),
      _message('m3'),
      _message('m4'),
    ];

    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();
    expect(reading.messageId, 'm2');
    final before = tester.getTopLeft(find.text('msg-m2')).dy;

    await tester.pumpWidget(const SizedBox.shrink());
    await tester.pump();
    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();

    expect(find.text('msg-m2'), findsOneWidget);
    final after = tester.getTopLeft(find.text('msg-m2')).dy;
    expect((after - before).abs(), lessThan(2));
  });

  testWidgets('streaming and append below the reader after scrolling up from latest do not move earlier messages',
      (tester) async {
    final reading = ChatReadingPosition();
    final messages = <ChatMessage>[
      for (var i = 1; i <= 6; i++) _message('m$i'),
    ];
    await tester.pumpWidget(_timeline(messages: messages, reading: reading));
    await tester.pumpAndSettle();
    expect(reading.atEnd, isTrue);

    await tester.drag(find.byType(ChatTimeline), const Offset(0, 500));
    await tester.pumpAndSettle();
    expect(reading.atEnd, isFalse);

    final anchor = find.text('msg-m3');
    expect(anchor, findsOneWidget);
    final before = tester.getTopLeft(anchor).dy;

    final updated = <ChatMessage>[
      ...messages.take(5),
      ChatMessage(
        id: 'm6',
        botId: 'director',
        author: MessageAuthor.bot,
        text: 'm6 streamed',
        createdAt: DateTime(2026, 11, 30),
        status: MessageStatus.streaming,
      ),
      _message('m7'),
    ];
    await tester.pumpWidget(_timeline(messages: updated, reading: reading));
    await tester.pumpAndSettle();

    final after = tester.getTopLeft(find.text('msg-m3')).dy;
    expect((after - before).abs(), lessThan(2));
    expect(find.text('查看新内容'), findsOneWidget);
    await tester.tap(find.text('查看新内容'));
    await tester.pumpAndSettle();
    expect(find.text('msg-m7'), findsOneWidget);
  });

  testWidgets('growth of a newer streaming row below the reader does not move an older anchor',
      (tester) async {
    final reading = ChatReadingPosition();
    final heights = <String, double>{
      'm1': 180,
      'm2': 180,
      'm3': 180,
      'm4': 180,
      'm5': 180,
      'm6': 180,
    };
    Widget buildTimeline(List<ChatMessage> messages) => MaterialApp(
          theme: ThemeData(
            platform: TargetPlatform.windows,
            splashFactory: InkRipple.splashFactory,
          ),
          home: Scaffold(
            body: ChatTimeline(
              messages: messages,
              readingPosition: reading,
              buildMessage: (context, message) => SizedBox(
                height: heights[message.id] ?? 180,
                child: Text('msg-${message.id}'),
              ),
            ),
          ),
        );

    final messages = <ChatMessage>[
      for (var i = 1; i <= 6; i++) _message('m$i'),
    ];
    await tester.pumpWidget(buildTimeline(messages));
    await tester.pumpAndSettle();
    await tester.drag(find.byType(ChatTimeline), const Offset(0, 500));
    await tester.pumpAndSettle();

    expect(reading.atEnd, isFalse);
    expect(find.text('msg-m3'), findsOneWidget);
    final before = tester.getTopLeft(find.text('msg-m3')).dy;

    heights['m6'] = 560;
    final streaming = ChatMessage(
      id: 'm6',
      botId: 'director',
      author: MessageAuthor.bot,
      text: 'm6 streamed a much longer reply',
      createdAt: DateTime(2026, 11, 30),
      status: MessageStatus.streaming,
    );
    await tester.pumpWidget(
      buildTimeline(<ChatMessage>[...messages.take(5), streaming]),
    );
    await tester.pumpAndSettle();

    final after = tester.getTopLeft(find.text('msg-m3')).dy;
    expect((after - before).abs(), lessThan(2));
    expect(find.text('查看新内容'), findsOneWidget);
  });
}
