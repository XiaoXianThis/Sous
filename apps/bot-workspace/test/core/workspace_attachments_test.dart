import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:bot_workspace/core/workspace_attachments.dart';
import 'package:bot_workspace/core/workspace_models.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

void main() {
  late Directory dataDirectory;
  late WorkspaceAttachments attachments;

  setUp(() async {
    dataDirectory = await Directory.systemTemp.createTemp(
      'workspace_attachments_test_',
    );
    attachments = WorkspaceAttachments(dataDirectory);
  });

  tearDown(() async {
    if (dataDirectory.existsSync()) {
      dataDirectory.deleteSync(recursive: true);
    }
  });

  test('importPath copies the file into app data and drops the source path',
      () async {
    final chosenDirectory = Directory(p.join(dataDirectory.path, 'chosen'));
    final source = File(p.join(chosenDirectory.path, 'shot.png'));
    await source.create(recursive: true);
    final bytes = _pngBytes();
    await source.writeAsBytes(bytes);

    final attachment = await attachments.importPath(source.path);
    final second = await attachments.importPath(source.path);

    expect(attachment.name, 'shot.png');
    expect(attachment.mimeType, 'image/png');
    expect(attachment.size, bytes.length);
    expect(attachment.id, matches(RegExp(r'^[0-9a-f]{32}$')));
    expect(second.id, isNot(attachment.id));
    expect(attachment.path, isNot(source.path));
    expect(attachment.path, isNot(contains(chosenDirectory.path)));
    expect(
      p.isWithin(p.canonicalize(attachments.attachmentsDirectory.path),
          p.canonicalize(attachment.path)),
      isTrue,
    );
    expect(await File(attachment.path).readAsBytes(), bytes);
    expect(await File(second.path).readAsBytes(), bytes);
  });

  test('clipboard-style names cannot escape the attachments directory',
      () async {
    final bytes = _pngBytes();
    const hostileNames = <String>[
      '../../secrets.png',
      r'C:\Users\someone\private\shot.png',
      r'folder\..\..\evil.png',
      '/etc/passwd',
      '..',
    ];

    for (final name in hostileNames) {
      final attachment = await attachments.importBytes(name, bytes);
      final canonicalStore =
          p.canonicalize(attachments.attachmentsDirectory.path);
      expect(
        p.isWithin(canonicalStore, p.canonicalize(attachment.path)),
        isTrue,
        reason: 'name $name escaped to ${attachment.path}',
      );
      expect(attachment.name, isNot(contains('/')));
      expect(attachment.name, isNot(contains(r'\')));
      expect(attachment.name, isNot(contains('..')));
      expect(await File(attachment.path).readAsBytes(), bytes);
    }

    expect(File(p.join(dataDirectory.path, 'secrets.png')).existsSync(), isFalse);
    expect(File(p.join(dataDirectory.path, 'evil.png')).existsSync(), isFalse);
  });

  test('images produces typed OMP image parts for supported MIME types',
      () async {
    final samples = <String, Uint8List>{
      'image/jpeg': _jpegBytes(),
      'image/png': _pngBytes(),
      'image/gif': _gifBytes(),
      'image/webp': _webpBytes(),
    };
    final stored = <Attachment>[];
    for (final sample in samples.entries) {
      stored.add(
        await attachments.importBytes('sample', sample.value),
      );
    }

    final parts = await attachments.images(stored);

    expect(parts.length, samples.length);
    final mimeTypes = samples.keys.toList();
    final expectedBytes = samples.values.toList();
    for (var index = 0; index < parts.length; index++) {
      expect(parts[index]['type'], 'image');
      expect(parts[index]['mimeType'], mimeTypes[index]);
      expect(
        base64.decode(parts[index]['data'] as String),
        expectedBytes[index],
      );
    }
  });

  test('unsupported attachments throw with names and are classified', () async {
    final png = await attachments.importBytes('ok.png', _pngBytes());
    final pdf = await attachments.importBytes(
      'notes.pdf',
      Uint8List.fromList('%PDF-1.4\n1 0 obj\n'.codeUnits),
    );

    final classification = attachments.classify(<Attachment>[png, pdf]);
    expect(classification.supported, <Attachment>[png]);
    expect(classification.unsupported, <Attachment>[pdf]);
    expect(classification.hasUnsupported, isTrue);

    try {
      await attachments.images(<Attachment>[png, pdf]);
      fail('unsupported attachment must not be silently dropped');
    } on UnsupportedAttachment catch (error) {
      expect(error.names, <String>['notes.pdf']);
      expect(error.mimeTypes, <String>['application/pdf']);
      expect(error.detail['notes.pdf'], contains('application/pdf'));
    }
  });

  test('images rejects foreign paths and content that does not match MIME',
      () async {
    final outside = File(p.join(dataDirectory.path, 'outside.png'));
    await outside.writeAsBytes(_pngBytes());
    final foreign = Attachment(
      id: 'foreign',
      name: 'outside.png',
      path: outside.path,
      mimeType: 'image/png',
      size: outside.lengthSync(),
    );
    final traversal = Attachment(
      id: 'traversal',
      name: 'outside.png',
      path: p.join(
        attachments.attachmentsDirectory.path,
        '..',
        'outside.png',
      ),
      mimeType: 'image/png',
      size: outside.lengthSync(),
    );
    await expectLater(
      attachments.images(<Attachment>[foreign]),
      throwsA(isA<InvalidAttachment>()),
    );
    await expectLater(
      attachments.images(<Attachment>[traversal]),
      throwsA(isA<InvalidAttachment>()),
    );

    final stored = await attachments.importBytes('mismatch.png', _pngBytes());
    await File(stored.path)
        .writeAsBytes(Uint8List.fromList('not an image'.codeUnits));
    await expectLater(
      attachments.images(<Attachment>[stored]),
      throwsA(isA<InvalidAttachment>()),
    );
  });

  test('payload quotes well-known text files beside inline images', () async {
    final image = await attachments.importBytes('shot.png', _pngBytes());
    final json = await attachments.importBytes(
      'config.json',
      Uint8List.fromList('{"ok": true}\n'.codeUnits),
    );
    final csv = await attachments.importBytes(
      'rows.csv',
      Uint8List.fromList('a,b\n1,2\n'.codeUnits),
    );
    final source = await attachments.importBytes(
      'main.dart',
      Uint8List.fromList('void main() {}\n'.codeUnits),
    );

    final result = await attachments.payload(<Attachment>[
      image,
      json,
      csv,
      source,
    ]);

    expect(result.images.length, 1);
    expect(result.images.single['type'], 'image');
    expect(result.images.single['mimeType'], 'image/png');
    expect(
      base64.decode(result.images.single['data'] as String),
      _pngBytes(),
    );
    expect(
      result.files.map((file) => file.name).toList(),
      <String>['config.json', 'rows.csv', 'main.dart'],
    );
    expect(
      result.files.map((file) => file.text).toList(),
      <String>['{"ok": true}\n', 'a,b\n1,2\n', 'void main() {}\n'],
    );
    expect(await attachments.images(<Attachment>[image]), result.images);
  });

  test('payload strips a UTF-8 BOM and enforces the per-file text bound',
      () async {
    final withBom = await attachments.importBytes(
      'bom.txt',
      Uint8List.fromList(<int>[
        0xEF, 0xBB, 0xBF, //
        ...utf8.encode('hello 世界'),
      ]),
    );
    final bomResult = await attachments.payload(<Attachment>[withBom]);
    expect(bomResult.images, isEmpty);
    expect(bomResult.files.single.name, 'bom.txt');
    expect(bomResult.files.single.text, 'hello 世界');

    final oversized = await attachments.importBytes(
      'big.txt',
      Uint8List.fromList(List<int>.filled(maxAttachmentTextBytes + 1, 0x61)),
    );
    await expectLater(
      attachments.payload(<Attachment>[oversized]),
      throwsA(isA<InvalidAttachment>()),
    );
  });

  test('payload rejects malformed UTF-8 and binary text', () async {
    final malformed = await attachments.importBytes(
      'bad.txt',
      Uint8List.fromList(<int>[0xC3, 0x28]),
    );
    final binary = await attachments.importBytes(
      'program.txt',
      Uint8List.fromList(<int>[0x4D, 0x5A, 0x00, 0x01, 0x0B]),
    );
    await expectLater(
      attachments.payload(<Attachment>[malformed]),
      throwsA(isA<InvalidAttachment>()),
    );
    await expectLater(
      attachments.payload(<Attachment>[binary]),
      throwsA(isA<InvalidAttachment>()),
    );
  });

  test('payload reports unsupported types and validates text paths', () async {
    final text = await attachments.importBytes(
      'notes.txt',
      Uint8List.fromList('ok'.codeUnits),
    );
    final pdf = await attachments.importBytes(
      'notes.pdf',
      Uint8List.fromList('%PDF-1.4'.codeUnits),
    );
    try {
      await attachments.payload(<Attachment>[text, pdf]);
      fail('unsupported attachment must not be silently dropped');
    } on UnsupportedAttachment catch (error) {
      expect(error.names, <String>['notes.pdf']);
      expect(error.mimeTypes, <String>['application/pdf']);
    }
    // The existing images API still rejects text rather than embedding it.
    await expectLater(
      attachments.images(<Attachment>[text]),
      throwsA(isA<UnsupportedAttachment>()),
    );

    final outside = File(p.join(dataDirectory.path, 'outside.txt'));
    await outside.writeAsString('secret');
    final forged = Attachment(
      id: 'foreign-text',
      name: 'outside.txt',
      path: outside.path,
      mimeType: 'text/plain',
      size: outside.lengthSync(),
    );
    await expectLater(
      attachments.payload(<Attachment>[forged]),
      throwsA(isA<InvalidAttachment>()),
    );
  });
}

Uint8List _pngBytes() => Uint8List.fromList(<int>[
      0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, //
      0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52, //
      0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, //
    ]);

Uint8List _jpegBytes() => Uint8List.fromList(<int>[
      0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 0x4A, 0x46, //
      0x49, 0x46, 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, //
      0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9, //
    ]);

Uint8List _gifBytes() => Uint8List.fromList(<int>[
      ...'GIF89a'.codeUnits,
      0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
    ]);

Uint8List _webpBytes() => Uint8List.fromList(<int>[
      ...'RIFF'.codeUnits,
      0x10, 0x00, 0x00, 0x00,
      ...'WEBPVP8 '.codeUnits,
      0x00, 0x00, 0x00, 0x00,
    ]);
