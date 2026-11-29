import 'dart:async';

import 'package:bot_workspace/ui/search_panel.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

Widget _panel({
  required List<SearchScope> bots,
  required List<SearchScope> projects,
  required Future<List<SearchHit>> Function(String, String?, String?) onSearch,
  required ValueChanged<SearchHit> onOpen,
}) =>
    MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Scaffold(
        body: SearchPanel(
          bots: bots,
          projects: projects,
          onSearch: onSearch,
          onOpen: onOpen,
        ),
      ),
    );

void main() {
  testWidgets('late result from an older query cannot replace the latest search results',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(1000, 800));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final oldRequest = Completer<List<SearchHit>>();
    final latestRequest = Completer<List<SearchHit>>();
    final opened = <SearchHit>[];

    await tester.pumpWidget(
      _panel(
        bots: const <SearchScope>[SearchScope(id: 'bot-1', title: '项目总监')],
        projects: const <SearchScope>[],
        onOpen: opened.add,
        onSearch: (query, botId, projectId) {
          if (query == 'old') return oldRequest.future;
          if (query == 'latest') return latestRequest.future;
          return Future<List<SearchHit>>.value(const <SearchHit>[]);
        },
      ),
    );

    await tester.enterText(
      find.widgetWithText(TextField, '搜索消息与项目决定'),
      'old',
    );
    await tester.pump();
    await tester.enterText(
      find.widgetWithText(TextField, '搜索消息与项目决定'),
      'latest',
    );
    await tester.pump();

    latestRequest.complete(<SearchHit>[
      const SearchHit(
        id: 'latest-hit',
        botId: 'bot-1',
        messageId: 'm9',
        title: '最新结果',
        excerpt: '最新关键词命中的原话',
      ),
    ]);
    await tester.pumpAndSettle();
    expect(find.text('最新结果'), findsOneWidget);

    oldRequest.complete(<SearchHit>[
      const SearchHit(
        id: 'old-hit',
        botId: 'bot-1',
        messageId: 'm1',
        title: '过期结果',
        excerpt: '旧关键词命中的原话',
      ),
    ]);
    await tester.pump();
    expect(find.text('过期结果'), findsNothing);
    expect(find.text('最新结果'), findsOneWidget);
    expect(opened, isEmpty);
  });

  testWidgets('stable hit ids keep two views of the same original message routable',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(1000, 800));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final opened = <SearchHit>[];
    const hits = <SearchHit>[
      SearchHit(
        id: 'hit-message',
        botId: 'bot-1',
        messageId: 'm9',
        title: '消息视角',
        excerpt: '同一原话的消息片段',
      ),
      SearchHit(
        id: 'hit-decision',
        botId: 'bot-1',
        messageId: 'm9',
        title: '决定视角',
        excerpt: '同一原话的决定片段',
      ),
    ];

    await tester.pumpWidget(
      _panel(
        bots: const <SearchScope>[SearchScope(id: 'bot-1', title: '项目总监')],
        projects: const <SearchScope>[],
        onOpen: opened.add,
        onSearch: (query, botId, projectId) async => hits,
      ),
    );

    await tester.enterText(
      find.widgetWithText(TextField, '搜索消息与项目决定'),
      '同一原话',
    );
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey<String>('hit-message')), findsOneWidget);
    expect(find.byKey(const ValueKey<String>('hit-decision')), findsOneWidget);
    expect(find.text('消息视角'), findsOneWidget);
    expect(find.text('决定视角'), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey<String>('hit-message')));
    await tester.pump();
    expect(opened.single.id, 'hit-message');
    expect(opened.single.messageId, 'm9');

    await tester.tap(find.byKey(const ValueKey<String>('hit-decision')));
    await tester.pump();
    expect(opened, hasLength(2));
    expect(opened.last.id, 'hit-decision');
    expect(opened.last.messageId, 'm9');
    expect(opened.last.botId, 'bot-1');
  });
}
