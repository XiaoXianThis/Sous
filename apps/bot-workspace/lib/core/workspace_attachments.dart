/// Attachment persistence and OMP image shaping for the bot workspace.
///
/// A user-chosen file is copied into the application's own data directory as
/// soon as it is imported. The original location is never retained: sending
/// an attachment does not grant any access to its parent directory, and a
/// resend reuses the copy made by the first import. Only files inside this
/// store, whose bytes still match their recorded MIME type, are loaded.
///
/// Source: work/specs/bot-workspace/requirements.md lines 29 and 32.
library;

import 'dart:convert';
import 'dart:io';
import 'dart:math';
import 'dart:typed_data';

import 'package:mime/mime.dart';
import 'package:path/path.dart' as p;

import 'workspace_models.dart';

/// MIME types that OMP accepts as inline image content.
const Set<String> supportedImageMimeTypes = <String>{
  'image/jpeg',
  'image/png',
  'image/gif',
  'image/webp',
};

/// Whether [mimeType] can be forwarded as an OMP inline image.
bool isSupportedImageMime(String mimeType) =>
    supportedImageMimeTypes.contains(mimeType.trim().toLowerCase());

/// Largest text attachment accepted for inline quoting, per file.
const int maxAttachmentTextBytes = 1024 * 1024;

/// Text formats that may be quoted into a prompt. Binaries, archives and
/// executables are deliberately absent and must be reported as unsupported.
const Set<String> supportedTextMimeTypes = <String>{
  'application/json',
  'application/ld+json',
  'application/xml',
  'application/xhtml+xml',
  'application/javascript',
  'application/typescript',
  'application/yaml',
  'application/x-yaml',
  'application/x-sh',
  'application/x-shellscript',
  'application/x-python',
  'application/x-perl',
  'application/x-ruby',
  'application/sql',
};

/// Whether [mimeType] is declarative text that can be quoted verbatim.
bool isSupportedTextMime(String mimeType) {
  final normalized = mimeType.trim().toLowerCase();
  return normalized.startsWith('text/') ||
      supportedTextMimeTypes.contains(normalized);
}

/// An attachment whose kind the model cannot process.
///
/// [names] and [mimeTypes] let a controller say exactly which attachments
/// were rejected instead of silently dropping them.
class UnsupportedAttachment implements Exception {
  const UnsupportedAttachment(
    this.names, {
    this.mimeTypes = const <String>[],
    this.detail = const <String, String>{},
  });

  final List<String> names;
  final List<String> mimeTypes;

  /// Per-name explanation, suitable for a controller detail message.
  final Map<String, String> detail;

  List<String> get unsupportedNames => names;

  @override
  String toString() {
    final reasons = detail.values.where((value) => value.isNotEmpty).join('; ');
    return 'UnsupportedAttachment: ${names.join(', ')}'
        '${reasons.isEmpty ? '' : ' ($reasons)'}';
  }
}

/// A stored attachment failed validation before it could be loaded.
class InvalidAttachment implements Exception {
  const InvalidAttachment(this.name, this.reason);

  final String name;
  final String reason;

  @override
  String toString() => 'InvalidAttachment: $name $reason';
}

/// Classification result used to explain unsupported attachments in a
/// controller before anything is sent to the model.
class AttachmentClassification {
  const AttachmentClassification({
    required this.supported,
    required this.unsupported,
  });

  final List<Attachment> supported;
  final List<Attachment> unsupported;

  bool get hasUnsupported => unsupported.isNotEmpty;
}

/// The set of Windows device names that cannot be used as file names.
const Set<String> _reservedWindowsNames = <String>{
  'CON',
  'PRN',
  'AUX',
  'NUL',
  'COM1',
  'COM2',
  'COM3',
  'COM4',
  'COM5',
  'COM6',
  'COM7',
  'COM8',
  'COM9',
  'LPT1',
  'LPT2',
  'LPT3',
  'LPT4',
  'LPT5',
  'LPT6',
  'LPT7',
  'LPT8',
  'LPT9',
};

/// Reduces a possibly hostile clipboard/file-picker name to a bare, safe
/// file name. Neither slash style, nor `..`, nor a Windows drive prefix can
/// escape the attachments directory after this.
String sanitizeAttachmentName(String rawName) {
  var name = rawName.replaceAll(r'\', '/');
  final separator = name.lastIndexOf('/');
  if (separator >= 0) name = name.substring(separator + 1);

  name = name.replaceAll(RegExp(r'[\x00-\x1F\x7F<>:"/|?*]'), '').trim();
  while (name.isNotEmpty && (name.endsWith('.') || name.endsWith(' '))) {
    name = name.substring(0, name.length - 1).trimRight();
  }
  if (_reservedWindowsNames.contains(name.split('.').first.toUpperCase())) {
    name = '_$name';
  }
  if (name.isEmpty || name == '.' || name == '..') name = 'attachment';
  if (name.length > 120) name = name.substring(0, 120);
  return name;
}

/// Detects the MIME type from the file's own magic bytes first, falling back
/// to its (sanitized) extension. Bytes are authoritative for images.
String detectAttachmentMime(String name, Uint8List bytes) =>
    lookupMimeType(name, headerBytes: _header(bytes)) ??
    'application/octet-stream';

/// Detects a MIME type from content alone; used to re-check stored bytes.
String? sniffAttachmentMime(Uint8List bytes) =>
    bytes.isEmpty ? null : lookupMimeType('', headerBytes: _header(bytes));

/// Decodes validated UTF-8 text, dropping an optional BOM. Binary bytes and
/// malformed UTF-8 are reported rather than replaced with U+FFFD.
String decodeAttachmentText(String name, Uint8List bytes) {
  if (bytes.isEmpty) return '';
  if (bytes.length > maxAttachmentTextBytes) {
    throw InvalidAttachment(
      name,
      'text exceeds $maxAttachmentTextBytes bytes',
    );
  }
  var start = 0;
  if (bytes.length >= 3 &&
      bytes[0] == 0xEF &&
      bytes[1] == 0xBB &&
      bytes[2] == 0xBF) {
    start = 3;
  }
  for (var index = start; index < bytes.length; index++) {
    final byte = bytes[index];
    if (byte == 0 ||
        byte == 0x7F ||
        (byte < 0x20 && byte != 0x09 && byte != 0x0A && byte != 0x0D)) {
      throw InvalidAttachment(name, 'binary control byte in text attachment');
    }
  }
  try {
    return utf8.decode(
      Uint8List.sublistView(bytes, start),
      allowMalformed: false,
    );
  } on FormatException {
    throw InvalidAttachment(name, 'text attachment is not valid UTF-8');
  }
}

Uint8List _header(Uint8List bytes) => bytes.length > defaultMagicNumbersMaxLength
    ? Uint8List.sublistView(bytes, 0, defaultMagicNumbersMaxLength)
    : bytes;

/// Copies user-selected files into `<dataDirectory>/attachments` and exposes
/// them to the model only as validated inline images or quoted text.
class WorkspaceAttachments {
  WorkspaceAttachments(this.dataDirectory)
      : attachmentsDirectory = Directory(
          p.join(dataDirectory.path, 'attachments'),
        ) {
    _random = Random.secure();
  }

  final Directory dataDirectory;
  final Directory attachmentsDirectory;

  late final Random _random;

  /// Generates a fresh, unpredictable, file-name-safe identity.
  String _newId() => List<int>.generate(16, (_) => _random.nextInt(256))
      .map((byte) => byte.toRadixString(16).padLeft(2, '0'))
      .join();

  /// Copies a user-chosen file into the private attachments store. The source
  /// path is used only to read bytes and take a basename; it is never stored.
  Future<Attachment> importPath(String path) async {
    final source = File(path);
    if (!await source.exists()) {
      throw FileSystemException('Attachment source not found', path);
    }
    final bytes = await source.readAsBytes();
    final name = sanitizeAttachmentName(
      p.basename(path.replaceAll(r'\', '/')),
    );
    return _store(name, bytes);
  }

  /// Stores clipboard/dropped bytes under a sanitized display name.
  Future<Attachment> importBytes(String name, Uint8List bytes) async {
    return _store(sanitizeAttachmentName(name), bytes);
  }

  Future<Attachment> _store(String name, Uint8List bytes) async {
    await attachmentsDirectory.create(recursive: true);
    final mimeType = detectAttachmentMime(name, bytes);
    while (true) {
      final id = _newId();
      final directory = Directory(p.join(attachmentsDirectory.path, id));
      if (await directory.exists()) continue;
      await directory.create(recursive: true);
      final file = File(p.join(directory.path, name));
      await file.writeAsBytes(bytes, flush: true);
      return Attachment(
        id: id,
        name: name,
        path: file.path,
        mimeType: mimeType,
        size: bytes.length,
      );
    }
  }

  /// Splits [attachments] into model-ready images and rejected attachments.
  /// A controller can use this to show which items need another format.
  AttachmentClassification classify(List<Attachment> attachments) {
    final supported = <Attachment>[];
    final unsupported = <Attachment>[];
    for (final attachment in attachments) {
      if (isSupportedImageMime(attachment.mimeType)) {
        supported.add(attachment);
      } else {
        unsupported.add(attachment);
      }
    }
    return AttachmentClassification(
      supported: supported,
      unsupported: unsupported,
    );
  }

  /// Builds typed OMP image parts. Any unsupported attachment throws with its
  /// names rather than being dropped; stored paths and bytes are re-checked.
  Future<List<Map<String, Object?>>> images(
    List<Attachment> attachments,
  ) async {
    _throwUnsupported(classify(attachments).unsupported);
    final parts = <Map<String, Object?>>[];
    for (final attachment in attachments) {
      parts.add(await _imagePart(attachment));
    }
    return parts;
  }

  /// Builds the full model payload: inline images plus safely quoted text
  /// files. Unsupported kinds are reported by name; paths and bytes are
  /// re-validated for both groups.
  Future<({
    List<Map<String, Object?>> images,
    List<({String name, String text})> files,
  })> payload(List<Attachment> attachments) async {
    final rejected = <Attachment>[];
    for (final attachment in attachments) {
      if (!isSupportedImageMime(attachment.mimeType) &&
          !isSupportedTextMime(attachment.mimeType)) {
        rejected.add(attachment);
      }
    }
    _throwUnsupported(rejected);

    final images = <Map<String, Object?>>[];
    final files = <({String name, String text})>[];
    for (final attachment in attachments) {
      if (isSupportedImageMime(attachment.mimeType)) {
        images.add(await _imagePart(attachment));
      } else {
        final bytes = await _readStored(
          attachment,
          maxBytes: maxAttachmentTextBytes,
        );
        files.add((
          name: attachment.name,
          text: decodeAttachmentText(attachment.name, bytes),
        ));
      }
    }
    return (images: images, files: files);
  }

  void _throwUnsupported(List<Attachment> rejected) {
    if (rejected.isEmpty) return;
    throw UnsupportedAttachment(
      rejected.map((attachment) => attachment.name).toList(growable: false),
      mimeTypes: rejected
          .map((attachment) => attachment.mimeType)
          .toList(growable: false),
      detail: <String, String>{
        for (final attachment in rejected)
          attachment.name: 'unsupported MIME ${attachment.mimeType}',
      },
    );
  }

  Future<Map<String, Object?>> _imagePart(Attachment attachment) async {
    final bytes = await _readStored(attachment);
    final declaredMime = attachment.mimeType.trim().toLowerCase();
    final actualMime = sniffAttachmentMime(bytes);
    if (actualMime == null ||
        !isSupportedImageMime(actualMime) ||
        actualMime != declaredMime) {
      throw InvalidAttachment(
        attachment.name,
        'content does not match ${attachment.mimeType}',
      );
    }
    return <String, Object?>{
      'type': 'image',
      'data': base64Encode(bytes),
      'mimeType': declaredMime,
    };
  }

  Future<Uint8List> _readStored(
    Attachment attachment, {
    int? maxBytes,
  }) async {
    final path = _ownPath(attachment);
    final file = File(path);
    late final FileStat stat;
    try {
      stat = await file.stat();
    } on FileSystemException {
      throw InvalidAttachment(attachment.name, 'stored file is missing');
    }
    if (stat.type != FileSystemEntityType.file) {
      throw InvalidAttachment(attachment.name, 'stored file is missing');
    }
    if (maxBytes != null && stat.size > maxBytes) {
      throw InvalidAttachment(
        attachment.name,
        'text exceeds $maxBytes bytes',
      );
    }

    // A symlink inside our tree must not lead to a file outside it.
    final realRoot = await attachmentsDirectory.resolveSymbolicLinks();
    final realPath = await file.resolveSymbolicLinks();
    if (!p.isWithin(realRoot, realPath)) {
      throw InvalidAttachment(
        attachment.name,
        'stored path leaves the attachments directory',
      );
    }
    return file.readAsBytes();
  }

  String _ownPath(Attachment attachment) {
    final raw = attachment.path.trim();
    if (raw.isEmpty) {
      throw InvalidAttachment(attachment.name, 'empty stored path');
    }
    final dataRoot = p.canonicalize(dataDirectory.path);
    final storeRoot = p.canonicalize(attachmentsDirectory.path);
    final absolute = p.isAbsolute(raw)
        ? p.normalize(raw)
        : p.join(dataRoot, raw);
    final canonical = p.canonicalize(absolute);
    if (!p.isWithin(storeRoot, canonical)) {
      throw InvalidAttachment(
        attachment.name,
        'stored path is outside the attachments directory',
      );
    }
    return canonical;
  }
}
