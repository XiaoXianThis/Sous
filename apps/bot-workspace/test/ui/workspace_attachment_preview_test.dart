import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:bot_workspace/core/workspace_attachments.dart';
import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/ui/workspace.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// These cases drive the real Workspace message chip and the real stored file.
// No runtime, model, or external process is involved: the only async work is
// the attachment read, which is allowed to finish inside tester.runAsync.
const _botId = 'preview-bot';
const _budget = 64 * 1024;
const _truncatedNotice = '\n\n（仅预览前 64 KiB）';
const _unsupported = '此文件不支持文本预览。';
const _empty = '这是一个空文件。';

Future<(Directory, WorkspaceController)> _openFixture({
  required String name,
  required Uint8List bytes,
  required String mimeType,
}) async {
  final data = await Directory.systemTemp.createTemp('attachment-preview-');
  try {
    // The production importer puts the bytes in the private attachment store;
    // the seeded chat message then references that stored copy only.
    final stored = await WorkspaceAttachments(data).importBytes(name, bytes);
    final attachment = Attachment(
      id: stored.id,
      name: stored.name,
      path: stored.path,
      mimeType: mimeType,
      size: stored.size,
    );
    const bot = Bot(id: _botId, name: '预览联系人', persona: '只读查看附件');
    final message = ChatMessage(
      id: 'msg-preview',
      botId: _botId,
      author: MessageAuthor.user,
      text: '请查看附件',
      createdAt: DateTime.utc(2026, 1, 1),
      status: MessageStatus.delivered,
      attachments: <Attachment>[attachment],
    );

    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    try {
      store.put('bot', bot.id, bot.toJson());
      store.put(
        'message',
        message.id,
        message.toJson(),
        ownerId: message.botId,
        searchText: message.text,
      );
    } finally {
      store.close();
    }

    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async =>
          throw StateError('No runtime in attachment preview test'),
    );
    return (data, host);
  } catch (_) {
    await data.delete(recursive: true);
    rethrow;
  }
}

Future<void> _mount(WidgetTester tester, WorkspaceController host) async {
  await tester.binding.setSurfaceSize(const Size(1200, 900));
  addTearDown(() => tester.binding.setSurfaceSize(null));
  await tester.pumpWidget(
    MaterialApp(
      theme: ThemeData(
        platform: TargetPlatform.windows,
        splashFactory: InkRipple.splashFactory,
      ),
      home: Workspace(controller: host, onSettings: () {}),
    ),
  );
  await tester.pumpAndSettle();
}

Future<void> _openPreview(WidgetTester tester, String name) async {
  final chip = find.widgetWithText(ActionChip, name);
  expect(chip, findsOneWidget);
  await tester.tap(chip.hitTestable());
  await tester.pump();

  // The preview future starts with a real dart:io read. Let the real event
  // loop deliver it between fake-async frames, then inspect the dialog only.
  var settled = false;
  for (var attempt = 0; attempt < 30; attempt++) {
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
    await tester.pump();
    if (find.byType(LinearProgressIndicator).evaluate().isEmpty) {
      settled = true;
      break;
    }
  }
  expect(settled, isTrue, reason: 'attachment preview did not finish reading');
  await tester.pumpAndSettle();
  expect(find.byType(AlertDialog), findsOneWidget);
  expect(find.widgetWithText(AlertDialog, name), findsOneWidget);
}

String _previewBody(WidgetTester tester) {
  final bodies = tester.widgetList<SelectableText>(
    find.descendant(
      of: find.byType(AlertDialog),
      matching: find.byType(SelectableText),
    ),
  );
  expect(bodies.length, 2, reason: 'metadata line and preview body');
  return bodies.last.data!;
}

Future<void> _closePreview(WidgetTester tester) async {
  await tester.tap(find.widgetWithText(TextButton, '关闭'));
  await tester.pumpAndSettle();
  expect(find.byType(AlertDialog), findsNothing);
}

Future<void> _finish(WidgetTester tester) async {
  expect(tester.takeException(), isNull);
  await tester.pumpWidget(const SizedBox.shrink());
}

void main() {
  testWidgets('BOM and a literal U+FFFD survive a non-text MIME preview',
      (tester) async {
    final body = 'const answer = "\uFFFD";\n中文正常';
    final bytes = Uint8List.fromList(<int>[
      0xEF,
      0xBB,
      0xBF,
      ...utf8.encode(body),
    ]);
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'bom-code.txt',
        bytes: bytes,
        mimeType: 'application/octet-stream',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'bom-code.txt');
    final preview = _previewBody(tester);
    expect(preview, body);
    expect(preview, contains('\uFFFD'));
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('a Chinese scalar crossing byte 65536 is not decoded as U+FFFD',
      (tester) async {
    final prefix = 'A' * (_budget - 1);
    final bytes = Uint8List.fromList(<int>[
      ...utf8.encode(prefix),
      ...utf8.encode('中'),
      ...utf8.encode('tail'),
    ]);
    expect(bytes.length, greaterThan(_budget));
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'boundary.txt',
        bytes: bytes,
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'boundary.txt');
    final preview = _previewBody(tester);
    expect(preview, startsWith(prefix));
    expect(preview, endsWith(_truncatedNotice));
    expect(preview, isNot(contains('\uFFFD')));
    expect(preview, isNot(contains('中')));
    expect(preview.length, prefix.length + _truncatedNotice.length);
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('malformed interior of a long text file is rejected',
      (tester) async {
    final bytes = Uint8List.fromList(<int>[
      ...utf8.encode('valid prefix\n'),
      0xFF,
      ...List<int>.filled(_budget + 32, 0x41),
    ]);
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'long-malformed.txt',
        bytes: bytes,
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'long-malformed.txt');
    expect(find.text(_unsupported), findsOneWidget);
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('malformed UTF-8 at a short EOF is rejected', (tester) async {
    final bytes = Uint8List.fromList(<int>[
      ...utf8.encode('short '),
      0xE4,
      0xB8,
    ]);
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'short-eof.txt',
        bytes: bytes,
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'short-eof.txt');
    expect(find.text(_unsupported), findsOneWidget);
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('binary NUL bytes are rejected', (tester) async {
    final bytes = Uint8List.fromList(<int>[
      ...utf8.encode('binary'),
      0x00,
      ...utf8.encode('tail'),
    ]);
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'binary-nul.txt',
        bytes: bytes,
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'binary-nul.txt');
    expect(find.text(_unsupported), findsOneWidget);
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('an empty file is reported as empty', (tester) async {
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'empty.txt',
        bytes: Uint8List(0),
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'empty.txt');
    expect(find.text(_empty), findsOneWidget);
    await _closePreview(tester);
    await _finish(tester);
  });

  testWidgets('a boundary lead with invalid continuation beyond it is rejected',
      (tester) async {
    // The 65536th byte is a plausible 3-byte lead, but the bytes the preview
    // must look ahead to are ASCII, so this is malformed, not a split scalar.
    final bytes = Uint8List.fromList(<int>[
      ...List<int>.filled(_budget - 1, 0x41),
      0xE4,
      0x41,
      0x42,
      ...List<int>.filled(16, 0x43),
    ]);
    expect(bytes.length, greaterThan(_budget));
    final (data, host) = (await tester.runAsync(
      () => _openFixture(
        name: 'bad-continuation.txt',
        bytes: bytes,
        mimeType: 'text/plain',
      ),
    ))!;
    addTearDown(() => data.delete(recursive: true));
    addTearDown(host.close);
    await _mount(tester, host);

    await _openPreview(tester, 'bad-continuation.txt');
    expect(find.text(_unsupported), findsOneWidget);
    await _closePreview(tester);
    await _finish(tester);
  });
}
