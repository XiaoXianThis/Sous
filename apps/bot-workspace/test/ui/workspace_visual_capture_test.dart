// Offscreen PNG capture harness for the desktop layout comparison.
//
// Run from apps/bot-workspace with an opt-in output directory:
//   BOT_WORKSPACE_VISUAL_OUT=/absolute/dir \
//     flutter test test/ui/workspace_visual_capture_test.dart
//
// The runner is a headless `flutter test` process: no window is opened, no
// user data directory is read, and each scene uses a throwaway temp SQLite
// store. All text uses one licensed system CJK font loaded under the stable
// family name `VisualCaptureCJK`, so before/after captures use exactly the
// same glyphs regardless of the production theme's font fallback settings.
//
// Fixtures are synthetic only: no credentials, no real project, no model run.

import 'dart:io';
import 'dart:ui' as ui;

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/ui/item_cards.dart';
import 'package:bot_workspace/ui/model_settings.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

const String _outputEnv = 'BOT_WORKSPACE_VISUAL_OUT';
const String _captureFont = 'VisualCaptureCJK';

const List<Size> _captureSizes = <Size>[
  Size(800, 628),
  Size(1280, 800),
];

const List<String> _captureScenes = <String>[
  'model_settings',
  'empty_workspace',
  'conversation',
  'team_delivery',
];

List<String> _fontCandidates() {
  if (Platform.isWindows) {
    return const <String>[
      r'C:\Windows\Fonts\simhei.ttf',
      r'C:\Windows\Fonts\simkai.ttf',
      r'C:\Windows\Fonts\Deng.ttf',
    ];
  }
  if (Platform.isMacOS) {
    return const <String>[
      '/System/Library/Fonts/Supplemental/Arial Unicode.ttf',
      '/System/Library/Fonts/PingFang.ttc',
      '/System/Library/Fonts/Hiragino Sans GB.ttc',
    ];
  }
  return const <String>[
    '/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc',
    '/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc',
  ];
}

Future<bool> _loadFontFamily(String family, Iterable<String> candidates) async {
  for (final candidate in candidates) {
    final file = File(candidate);
    if (!file.existsSync()) continue;
    try {
      final bytes = await file.readAsBytes();
      final loader = FontLoader(family)
        ..addFont(Future<ByteData>.value(ByteData.sublistView(bytes)));
      await loader.load();
      return true;
    } on Object {
      // Some engines reject font collections; try the next candidate.
      continue;
    }
  }
  return false;
}

Future<bool> _loadCaptureFont() =>
    _loadFontFamily(_captureFont, _fontCandidates());

/// Ships with the Flutter SDK, not the app: test-only so icons are legible.
String _materialIconsFontPath() {
  final cache = File(Platform.resolvedExecutable).parent.parent.parent.parent;
  return p.join(
    cache.path,
    'artifacts',
    'material_fonts',
    'materialicons-regular.otf',
  );
}

Future<bool> _loadMaterialIcons() =>
    _loadFontFamily('MaterialIcons', <String>[_materialIconsFontPath()]);

ThemeData _captureTheme() {
  final colors = ColorScheme.fromSeed(seedColor: const Color(0xff405bc3))
      .copyWith(primary: const Color(0xff405bc3), surface: Colors.white);
  return ThemeData(
    colorScheme: colors,
    scaffoldBackgroundColor: colors.surface,
    dividerColor: const Color(0xffd5d9df),
    useMaterial3: true,
    fontFamily: _captureFont,
    splashFactory: InkRipple.splashFactory,
  );
}

void _putBot(WorkspaceStore store, Bot bot) =>
    store.put('bot', bot.id, bot.toJson(), searchText: bot.name);

void _putMessage(WorkspaceStore store, ChatMessage message) => store.put(
      'message',
      message.id,
      message.toJson(),
      ownerId: message.botId,
      searchText: message.text,
    );

void _seedConversation(WorkspaceStore store) {
  const bots = <Bot>[
    Bot(id: 'supervisor', name: '主管', persona: '合成捕获：协调'),
    Bot(id: 'director', name: '项目总监', persona: '合成捕获：交付'),
    Bot(id: 'test-lead', name: '测试组长', persona: '合成捕获：回归'),
  ];
  for (final bot in bots) {
    _putBot(store, bot);
  }
  final base = DateTime.utc(2026, 11, 30, 10);
  final messages = <ChatMessage>[
    ChatMessage(
      id: 'cap-ordinary-u1',
      botId: 'director',
      author: MessageAuthor.user,
      text: '两个组现在卡在哪里？',
      createdAt: base,
      status: MessageStatus.delivered,
    ),
    ChatMessage(
      id: 'cap-ordinary-b1',
      botId: 'director',
      author: MessageAuthor.bot,
      authorBotId: 'director',
      text: '测试组已完成，发布组还在等你确认灰度范围。',
      createdAt: base.add(const Duration(minutes: 1)),
      status: MessageStatus.complete,
    ),
    ChatMessage(
      id: 'cap-ordinary-u2',
      botId: 'director',
      author: MessageAuthor.user,
      text: '先把范围定在 5%，半小时后看结果。',
      createdAt: base.add(const Duration(minutes: 2)),
      status: MessageStatus.delivered,
    ),
    ChatMessage(
      id: 'cap-ordinary-b2',
      botId: 'director',
      author: MessageAuthor.bot,
      authorBotId: 'director',
      text: '收到。灰度清单已整理，建议先看改动明细。',
      createdAt: base.add(const Duration(minutes: 3)),
      status: MessageStatus.complete,
    ),
    ChatMessage(
      id: 'cap-ordinary-b3',
      botId: 'director',
      author: MessageAuthor.bot,
      authorBotId: 'director',
      text: '如果没有异议，我按这个范围继续推进。',
      createdAt: base.add(const Duration(minutes: 4)),
      status: MessageStatus.complete,
    ),
  ];
  for (final message in messages) {
    _putMessage(store, message);
  }
}

void _seedTeamDelivery(WorkspaceStore store, Directory data) {
  final projectPath = p.join(data.path, 'synthetic-project');
  Directory(projectPath).createSync(recursive: true);
  const bots = <Bot>[
    Bot(id: 'supervisor', name: '主管', persona: '合成捕获：派工'),
    Bot(
      id: 'director',
      name: '项目总监',
      persona: '合成捕获：发版',
      projectId: 'cap-project',
    ),
    Bot(id: 'test-lead', name: '测试组长', persona: '合成捕获：回归'),
  ];
  for (final bot in bots) {
    _putBot(store, bot);
  }
  final project = Project(
    id: 'cap-project',
    name: '合成发版项目',
    path: projectPath,
  );
  store.put(
    'project',
    project.id,
    project.toJson(),
    searchText: project.name,
  );

  const itemId = 'cap-team-item';
  const itemMessageId = 'cap-team-b1';
  const item = WorkItem(
    id: itemId,
    title: '发版 v2.3',
    originBotId: 'supervisor',
    ownerBotId: 'director',
    projectId: 'cap-project',
    sourceMessageId: itemMessageId,
    status: WorkStatus.completed,
    authorization: WorkAuthorization.implementation,
    detail: '灰度范围 5%',
  );
  store.put('item', item.id, item.toJson(), searchText: item.title);

  final tasks = <WorkTask>[
    const WorkTask(
      id: 'cap-task-lead',
      itemId: itemId,
      title: '测试组长',
      status: WorkStatus.completed,
      detail: '回归完成',
    ),
    const WorkTask(
      id: 'cap-task-member',
      itemId: itemId,
      parentId: 'cap-task-lead',
      title: '回归组员',
      status: WorkStatus.completed,
      detail: '报告已交付',
    ),
    const WorkTask(
      id: 'cap-task-release',
      itemId: itemId,
      title: '发布组长',
      status: WorkStatus.awaitingDecision,
      detail: '灰度方案待确认',
    ),
  ];
  for (final task in tasks) {
    store.put('task', task.id, task.toJson(), searchText: task.title);
  }

  final handoff = Handoff(
    id: 'cap-team-handoff',
    itemId: itemId,
    fromBotId: 'supervisor',
    toBotId: 'director',
    text: '请按 5% 范围准备发版方案',
    createdAt: DateTime.utc(2026, 11, 30, 9, 55),
    status: HandoffStatus.completed,
    detail: '方案已回传原私聊',
  );
  store.put('handoff', handoff.id, handoff.toJson());

  final delivery = Delivery(
    id: 'cap-team-delivery',
    itemId: itemId,
    summary: '发版 v2.3 灰度方案已在独立副本验证',
    verification: const <String>['合成校验通过'],
    changes: const <DeliveryChange>[
      DeliveryChange(path: 'report.txt', kind: ChangeKind.added),
      DeliveryChange(path: 'rollout.md', kind: ChangeKind.modified),
      DeliveryChange(path: 'old-plan.txt', kind: ChangeKind.deleted),
    ],
    status: DeliveryStatus.pending,
    detail: '尚未写回原目录',
  );
  store.put('delivery', delivery.id, delivery.toJson());

  final base = DateTime.utc(2026, 11, 30, 10);
  final messages = <ChatMessage>[
    ChatMessage(
      id: 'cap-team-u1',
      botId: 'director',
      author: MessageAuthor.user,
      text: '请准备发版 v2.3 的灰度方案。',
      createdAt: base,
      status: MessageStatus.delivered,
    ),
    ChatMessage(
      id: itemMessageId,
      botId: 'director',
      author: MessageAuthor.bot,
      authorBotId: 'director',
      text: '已整理发版方案，等待确认应用。',
      createdAt: base.add(const Duration(minutes: 1)),
      status: MessageStatus.complete,
      itemId: itemId,
      deliveryId: delivery.id,
    ),
  ];
  for (final message in messages) {
    _putMessage(store, message);
  }
}

Future<WorkspaceController> _openController(Directory data, String scene) async {
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    switch (scene) {
      case 'empty_workspace':
        break;
      case 'conversation':
        _seedConversation(store);
        break;
      case 'team_delivery':
        _seedTeamDelivery(store, data);
        break;
    }
  } finally {
    store.close();
  }
  return WorkspaceController.open(
    data,
    startRuntime: (_) async => throw StateError(
      'Visual capture never starts a model runtime',
    ),
  );
}

Widget _sceneWidget(String scene, WorkspaceController? controller) {
  if (scene == 'model_settings') {
    return MaterialApp(
      debugShowCheckedModeBanner: false,
      theme: _captureTheme(),
      home: const Scaffold(
        body: ModelSettings(onSave: _noopSave),
      ),
    );
  }
  return MaterialApp(
    debugShowCheckedModeBanner: false,
    theme: _captureTheme(),
    home: Scaffold(
      body: Workspace(
        controller: controller!,
        onSettings: () {},
      ),
    ),
  );
}

Future<void> _noopSave(
  String provider,
  String model,
  String apiKey,
  ModelAuthSource authSource,
) async {}


Future<Uint8List> _captureScene(
  WidgetTester tester,
  String scene,
  Size size,
  WorkspaceController? controller,
) async {
  final boundaryKey = GlobalKey();
  await tester.pumpWidget(
    Directionality(
      textDirection: TextDirection.ltr,
      child: SizedBox(
        width: size.width,
        height: size.height,
        child: RepaintBoundary(
          key: boundaryKey,
          child: _sceneWidget(scene, controller),
        ),
      ),
    ),
  );
  await tester.pumpAndSettle();

  if (scene == 'conversation' || scene == 'team_delivery') {
    final director = find.text('项目总监');
    expect(director, findsOneWidget);
    await tester.tap(director);
    await tester.pumpAndSettle();
  }
  if (scene == 'team_delivery') {
    final open = find.byKey(ItemCard.openKey);
    expect(open, findsOneWidget);
    await tester.ensureVisible(open);
    await tester.pumpAndSettle();
    await tester.tap(open);
    await tester.pumpAndSettle();
  }

  final boundary = tester.renderObject<RenderRepaintBoundary>(
    find.byKey(boundaryKey),
  );
  final encoded = await tester.binding.runAsync<ByteData?>(() async {
    final image = await boundary.toImage(pixelRatio: 1.0);
    try {
      return await image.toByteData(format: ui.ImageByteFormat.png);
    } finally {
      image.dispose();
    }
  });
  if (encoded == null) throw StateError('Unable to encode PNG for $scene');
  return encoded.buffer.asUint8List(
    encoded.offsetInBytes,
    encoded.lengthInBytes,
  );
}

void _writePng(String scene, Size size, Uint8List bytes) {
  final output = Platform.environment[_outputEnv];
  if (output == null || output.isEmpty) return;
  final directory = Directory(output)..createSync(recursive: true);
  final name = '${scene}_${size.width.toInt()}x${size.height.toInt()}.png';
  File(p.join(directory.path, name)).writeAsBytesSync(bytes, flush: true);
}

void main() {
  final output = Platform.environment[_outputEnv];
  final skipCapture = output == null || output.isEmpty;

  if (!skipCapture) {
    setUpAll(() async {
      if (!await _loadCaptureFont()) {
        throw StateError(
          'No licensed system CJK font could be loaded for visual capture',
        );
      }
      if (!await _loadMaterialIcons()) {
        throw StateError(
          'MaterialIcons font could not be loaded from '
          '${_materialIconsFontPath()}',
        );
      }
    });
  }

  for (final size in _captureSizes) {
    for (final scene in _captureScenes) {
      testWidgets(
        'capture $scene at ${size.width.toInt()}x${size.height.toInt()}',
        (tester) async {
          await tester.binding.setSurfaceSize(size);
          addTearDown(() => tester.binding.setSurfaceSize(null));

          final data = Directory.systemTemp.createTempSync(
            'bot-workspace-visual-',
          );
          WorkspaceController? controller;
          addTearDown(() async {
            await tester.runAsync(() async {
              await controller?.close();
            });
            if (data.existsSync()) data.deleteSync(recursive: true);
          });
          if (scene != 'model_settings') {
            controller = await tester.runAsync(
              () => _openController(data, scene),
            );
          }

          final png = await _captureScene(tester, scene, size, controller);
          expect(png.length, greaterThan(1000));
          _writePng(scene, size, png);
        },
        skip: skipCapture,
      );
    }
  }
}
