/// Safe filesystem primitives for a delivery copy. **Not a sandbox.**
///
/// Every path level is canonicalized before use (Windows junctions whose Dart
/// type is not `link`, redirected parents and case/platform aliases are caught),
/// and guarded paths are re-checked before writes. Same-process Dart IO cannot
/// prove absence of adversarial concurrent TOCTOU races; callers serialize
/// applies and treat digests as evidence of bytes actually read here.
///
/// Paths are portable `'/'`-separated relative paths. `.git` metadata and its
/// aliases are explicitly skipped at any depth by [snapshotTree] and are never
/// copied or written back; [readTreeChildren] still reports such names so a
/// caller can refuse to delete a directory containing them.
library delivery_tree;

import 'dart:io';

import 'package:crypto/crypto.dart' show sha256;
import 'package:path/path.dart' as p;

/// One node in a delivery tree snapshot; equality is by value.
final class TreeEntry {
  const TreeEntry.directory() : isDirectory = true, digest = null;
  const TreeEntry.file(this.digest) : isDirectory = false;

  final bool isDirectory;
  final String? digest;

  @override
  bool operator ==(Object other) =>
      other is TreeEntry &&
      other.isDirectory == isDirectory &&
      other.digest == digest;

  @override
  int get hashCode => Object.hash(isDirectory, digest);

  @override
  String toString() =>
      isDirectory ? 'TreeEntry.directory()' : 'TreeEntry.file($digest)';
}

/// Thrown for unsafe paths, links, junctions, redirections and shape conflicts.
final class UnsafeDeliveryPath implements Exception {
  const UnsafeDeliveryPath(this.path);
  final String path;

  @override
  String toString() => 'UnsafeDeliveryPath: $path';

  @override
  bool operator ==(Object other) =>
      other is UnsafeDeliveryPath && other.path == path;

  @override
  int get hashCode => path.hashCode;
}

/// Validates a portable relative path; empty denotes the tree root.
///
/// Rejects absolute/drive paths, `.`/`..`, empty components, backslashes,
/// colons/ADS, reserved device names, control characters, Windows-invalid
/// characters, trailing dots/spaces, and reserved `.git`/`GIT~n` metadata.
void validateTreePath(String relative) {
  if (relative.isEmpty) return;
  if (relative.startsWith('/') ||
      relative.startsWith('\\') ||
      p.isAbsolute(relative) ||
      p.split(relative).first.contains(':')) {
    throw UnsafeDeliveryPath(relative);
  }
  for (final component in relative.split('/')) {
    if (component.isEmpty ||
        component == '.' ||
        component == '..' ||
        component.contains('\\') ||
        component.contains(':') ||
        component.endsWith('.') ||
        component.endsWith(' ')) {
      throw UnsafeDeliveryPath(component);
    }
    for (final codeUnit in component.codeUnits) {
      if (codeUnit < 32 || codeUnit == 127) throw UnsafeDeliveryPath(component);
    }
    for (final char in const <String>['<', '>', '"', '|', '?', '*']) {
      if (component.contains(char)) throw UnsafeDeliveryPath(component);
    }
    final stem = component.split('.').first.toUpperCase();
    if (_reserved.contains(stem) || isGitMetadataName(component)) {
      throw UnsafeDeliveryPath(component);
    }
  }
}

const Set<String> _reserved = {
  'CON',
  'PRN',
  'AUX',
  'NUL',
  'CONIN\$',
  'CONOUT\$',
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
  'COM¹',
  'COM²',
  'COM³',
  'COM¹²',
  'COM¹³',
  'COM²³',
  'COM¹²³',
  'LPT¹',
  'LPT²',
  'LPT³',
  'LPT¹²',
  'LPT¹³',
  'LPT²³',
  'LPT¹²³',
};

/// Whether [component] is Git metadata that must never enter a delivery tree.
///
/// Matches `.git` in any case and conservative Windows 8.3 aliases such as
/// `GIT~1`. Services can use this to reject selecting a `.git` directory as a
/// project root instead of bypassing snapshot exclusion.
bool isGitMetadataName(String component) {
  final lower = component.toLowerCase();
  final short = RegExp(r'^git~\d+$');
  return lower == '.git' ||
      short.hasMatch(lower) ||
      short.hasMatch(lower.split('.').first);
}

/// Joins a validated relative path onto [root].
String treePath(Directory root, String relative) {
  validateTreePath(relative);
  return p.joinAll([root.path, ...relative.split('/')]);
}

/// Returns an absolute normalized directory; [canonicalDirectory] still checks links.
Directory requireAbsoluteDirectory(String path) {
  if (path.trim().isEmpty) throw UnsafeDeliveryPath(path);
  return Directory(p.normalize(p.absolute(path)));
}

/// Canonicalizes a directory for enrollment: ancestors may contain links, but
/// the final component must be a real directory. Missing/non-directory/link
/// roots throw [UnsafeDeliveryPath] so removal/replacement reads as a conflict.
Future<Directory> canonicalDirectory(Directory directory) async {
  final absolute = Directory(p.normalize(directory.absolute.path));
  final components = <String>[];
  var cursor = absolute;
  while (true) {
    final parent = cursor.parent;
    if (parent.path == cursor.path) break;
    components.add(p.basename(cursor.path));
    cursor = parent;
  }
  var canonical = cursor.path;
  final levels = components.reversed.toList();
  for (var i = 0; i < levels.length; i++) {
    final literal = p.join(canonical, levels[i]);
    final type = await FileSystemEntity.type(literal, followLinks: false);
    if (type == FileSystemEntityType.link && i == levels.length - 1) {
      throw UnsafeDeliveryPath(literal);
    }
    if (type == FileSystemEntityType.link) {
      final resolved = p.normalize(
        await Directory(literal).resolveSymbolicLinks(),
      );
      if (await FileSystemEntity.type(resolved, followLinks: false) !=
          FileSystemEntityType.directory)
        throw UnsafeDeliveryPath(literal);
      canonical = resolved;
    } else if (type == FileSystemEntityType.directory) {
      canonical = literal;
    } else {
      throw UnsafeDeliveryPath(literal);
    }
  }
  final resolved = p.normalize(
    await Directory(canonical).resolveSymbolicLinks(),
  );
  if (!_samePath(canonical, resolved)) throw UnsafeDeliveryPath(canonical);
  return Directory(canonical);
}

/// Reads one entry; `null` means missing or blocked by a regular-file ancestor.
/// File digests are freshly computed by streaming SHA-256.
Future<TreeEntry?> readTreeEntry(
  Directory canonicalRoot,
  String relative,
) async {
  validateTreePath(relative);
  final root = await _requireCanonical(canonicalRoot);
  if (relative.isEmpty) return const TreeEntry.directory();
  final parts = relative.split('/');
  var current = root;
  for (var i = 0; i < parts.length; i++) {
    final path = p.join(current.path, parts[i]);
    final type = await _type(path);
    if (type == FileSystemEntityType.notFound) return null;
    await _assertLevel(path, type, relative);
    if (type == FileSystemEntityType.file) {
      if (i != parts.length - 1) return null;
      return TreeEntry.file(await _hash(File(path)));
    }
    current = Directory(path);
  }
  return const TreeEntry.directory();
}

/// Lists immediate child names (not full paths); `.git` names are reported as
/// untouchable children, never followed or hidden.
Future<Set<String>> readTreeChildren(
  Directory canonicalRoot,
  String relative,
) async {
  validateTreePath(relative);
  final root = await _requireCanonical(canonicalRoot);
  var current = root;
  for (final part in relative.split('/')) {
    if (part.isEmpty) continue;
    final path = p.join(current.path, part);
    final type = await _type(path);
    if (type == FileSystemEntityType.notFound ||
        type == FileSystemEntityType.file) {
      return <String>{};
    }
    await _assertLevel(path, type, relative);
    current = Directory(path);
  }
  final names = <String>{};
  final identities = <String>{};
  await for (final entity in current.list(followLinks: false)) {
    final name = p.basename(entity.path);
    if (isGitMetadataName(name)) {
      names.add(name);
      continue;
    }
    validateTreePath(name);
    final type = await _type(entity.path);
    await _assertLevel(entity.path, type, name);
    if (!identities.add(
      _identityKey(await _canonicalPathOf(entity.path, type)),
    )) {
      throw UnsafeDeliveryPath(name);
    }
    names.add(name);
  }
  return names;
}

/// Locates a regular tree file for private preview without reading or hashing;
/// the caller verifies the digest of the bytes it reads.
Future<File> locateTreeFile(Directory canonicalRoot, String relative) async {
  validateTreePath(relative);
  if (relative.isEmpty) throw UnsafeDeliveryPath(relative);
  final root = await _requireCanonical(canonicalRoot);
  final parts = relative.split('/');
  var current = root;
  for (var i = 0; i < parts.length; i++) {
    final path = p.join(current.path, parts[i]);
    final type = await _type(path);
    final last = i == parts.length - 1;
    if (last && type != FileSystemEntityType.file)
      throw UnsafeDeliveryPath(relative);
    if (!last && type != FileSystemEntityType.directory) {
      throw UnsafeDeliveryPath(relative);
    }
    await _assertLevel(path, type, relative);
    current = Directory(path);
  }
  return File(p.joinAll([root.path, ...parts]));
}

/// Snapshots [root]. Map keys are relative paths; directories (even empty)
/// and files are both present. `.git` metadata is skipped at any depth. With
/// [copyTo] (which must not exist and must be independent), a byte-for-byte
/// copy is created and the stored digest is of the copied bytes.
Future<Map<String, TreeEntry>> snapshotTree(
  Directory root, {
  Directory? copyTo,
}) async {
  final canonicalRoot = await canonicalDirectory(root);
  Directory? outputRoot;
  if (copyTo != null) {
    final name = p.basename(copyTo.path);
    validateTreePath(name);
    if (await _type(copyTo.path) != FileSystemEntityType.notFound) {
      throw FileSystemException('copyTo must not exist', copyTo.path);
    }
    final parent = await canonicalDirectory(copyTo.parent);
    final outputPath = p.join(parent.path, name);
    if (_isWithin(canonicalRoot.path, outputPath) ||
        _isWithin(outputPath, canonicalRoot.path)) {
      throw UnsafeDeliveryPath(copyTo.path);
    }
    await Directory(outputPath).create(recursive: false);
    outputRoot = Directory(outputPath);
  }

  final entries = <String, TreeEntry>{};
  Future<void> visit(Directory dir, String prefix, Directory? out) async {
    final canonical = await canonicalDirectory(dir);
    if (!_samePath(canonical.path, dir.path) ||
        !_isWithin(canonicalRoot.path, canonical.path)) {
      throw UnsafeDeliveryPath(dir.path);
    }
    final identities = <String>{};
    await for (final entity in dir.list(followLinks: false)) {
      final name = p.basename(entity.path);
      if (isGitMetadataName(name)) continue;
      validateTreePath(name);
      final relative = prefix.isEmpty ? name : '$prefix/$name';
      final type = await _type(entity.path);
      await _assertLevel(entity.path, type, relative);
      if (!identities.add(
        _identityKey(await _canonicalPathOf(entity.path, type)),
      )) {
        throw UnsafeDeliveryPath(relative);
      }
      if (type == FileSystemEntityType.directory) {
        entries[relative] = const TreeEntry.directory();
        Directory? childOut;
        if (out != null) {
          childOut = Directory(p.join(out.path, name));
          await childOut.create(recursive: false);
        }
        await visit(Directory(entity.path), relative, childOut);
      } else {
        String digest;
        if (out == null) {
          digest = await _hash(File(entity.path));
        } else {
          final copy = File(p.join(out.path, name));
          if (await _type(copy.path) != FileSystemEntityType.notFound) {
            throw UnsafeDeliveryPath(relative);
          }
          // File.copy preserves source mode, including Unix executable bits.
          await File(entity.path).copy(copy.path);
          final source = await _hash(File(entity.path));
          digest = await _hash(copy);
          if (digest != source) {
            throw FileSystemException(
              'Copied bytes differ from source',
              copy.path,
            );
          }
        }
        entries[relative] = TreeEntry.file(digest);
      }
    }
  }

  await visit(canonicalRoot, '', outputRoot);
  return entries;
}

/// Applies one compare-and-swap change. [expected] must match the current entry
/// (`null` = absent); [desired] `null` deletes non-recursively, a directory is
/// created exclusively, and a file is installed by a single atomic same-volume
/// rename of a fresh copy. File writes require a journal-owned [scratchName];
/// a private scratch directory is created in the target parent and left for
/// [discardApplicationScratch] if the application fails. Content digest
/// conflicts throw [StateError]; path-shape deviations throw
/// [UnsafeDeliveryPath]. Mutations are serialized by the caller, not here.
Future<void> mutateTreeEntry(
  Directory canonicalRoot,
  String relative, {
  required TreeEntry? expected,
  required TreeEntry? desired,
  File? content,
  String? scratchName,
}) async {
  validateTreePath(relative);
  if (relative.isEmpty) throw UnsafeDeliveryPath(relative);
  final root = await _requireCanonical(canonicalRoot);
  final parts = relative.split('/');
  final parent = await _openParent(
    root,
    parts.sublist(0, parts.length - 1),
    relative,
  );
  final target = p.join(parent.path, parts.last);
  final current = await readTreeEntry(root, relative);
  if (current != expected) throw UnsafeDeliveryPath(relative);
  await _assertParentSafe(parent, relative);

  if (desired == null) {
    final type = await _type(target);
    if (type == FileSystemEntityType.notFound) return;
    if (type == FileSystemEntityType.file) {
      await File(target).delete();
      return;
    }
    if (type == FileSystemEntityType.directory) {
      await for (final _ in Directory(target).list(followLinks: false)) {
        throw UnsafeDeliveryPath(relative);
      }
      await Directory(target).delete();
      return;
    }
    throw UnsafeDeliveryPath(relative);
  }

  if (desired.isDirectory) {
    final type = await _type(target);
    if (type == FileSystemEntityType.notFound) {
      await Directory(target).create(recursive: false);
      return;
    }
    if (type == FileSystemEntityType.directory && expected != null) return;
    throw UnsafeDeliveryPath(relative);
  }

  if (content == null || scratchName == null) {
    throw ArgumentError('File writes require content and scratchName');
  }
  _validateScratchName(scratchName);
  final source = await _requireRegularFile(content, relative);
  final scratch = Directory(p.join(parent.path, scratchName));
  if (await _type(scratch.path) != FileSystemEntityType.notFound) {
    throw UnsafeDeliveryPath(scratchName);
  }
  await scratch.create(recursive: false);
  final payload = File(p.join(scratch.path, 'payload'));
  if (await _type(payload.path) != FileSystemEntityType.notFound) {
    throw UnsafeDeliveryPath(scratchName);
  }
  await source.copy(payload.path);
  if (await _hash(payload) != desired.digest) {
    throw StateError('Content digest mismatch for "$relative"');
  }
  await _assertParentSafe(parent, relative);
  final type = await _type(target);
  if (type == FileSystemEntityType.notFound) {
    if (expected != null) throw UnsafeDeliveryPath(relative);
  } else if (type == FileSystemEntityType.file) {
    if (expected == null || expected.isDirectory)
      throw UnsafeDeliveryPath(relative);
    if (TreeEntry.file(await _hash(File(target))) != expected) {
      throw UnsafeDeliveryPath(relative);
    }
  } else {
    throw UnsafeDeliveryPath(relative);
  }
  await payload.rename(target);
  final scratchType = await _type(scratch.path);
  if (scratchType != FileSystemEntityType.directory) {
    throw UnsafeDeliveryPath(scratchName);
  }
  await _assertLevel(scratch.path, scratchType, scratchName);
  await scratch.delete();
}

/// Removes the scratch directory left by a journaled file application.
///
/// Per-level guarded; a missing scratch is a no-op. After a successful rename
/// the scratch is empty; before application it may hold exactly one regular
/// file named `payload`. Links, redirections and other entries throw
/// [UnsafeDeliveryPath]. The payload is deleted, then the scratch directory is
/// removed non-recursively.
Future<void> discardApplicationScratch(
  Directory canonicalRoot,
  String relative,
  String scratchName,
) async {
  _validateScratchName(scratchName);
  validateTreePath(relative);
  final root = await _requireCanonical(canonicalRoot);
  final parts = relative.split('/').where((part) => part.isNotEmpty).toList();
  final parentParts = parts.isEmpty
      ? parts
      : parts.sublist(0, parts.length - 1);
  final parent = await _openParent(root, parentParts, relative);
  final scratch = Directory(p.join(parent.path, scratchName));
  final type = await _type(scratch.path);
  if (type == FileSystemEntityType.notFound) return;
  if (type != FileSystemEntityType.directory)
    throw UnsafeDeliveryPath(scratchName);
  await _assertLevel(scratch.path, type, scratchName);
  final children = await scratch.list(followLinks: false).toList();
  if (children.isEmpty) {
    await scratch.delete();
    return;
  }
  if (children.length != 1 || p.basename(children.single.path) != 'payload') {
    throw UnsafeDeliveryPath(scratchName);
  }
  final payload = children.single.path;
  final payloadType = await _type(payload);
  if (payloadType != FileSystemEntityType.file)
    throw UnsafeDeliveryPath(scratchName);
  await _assertLevel(payload, payloadType, scratchName);
  await File(payload).delete();
  await scratch.delete();
}

Future<FileSystemEntityType> _type(String path) =>
    FileSystemEntity.type(path, followLinks: false);

Future<String> _hash(File file) async =>
    (await sha256.bind(file.openRead()).first).toString();

final RegExp _scratchNamePattern = RegExp(r'^\.bot-workspace-[0-9a-fA-F]{32}$');

void _validateScratchName(String name) {
  validateTreePath(name);
  if (!_scratchNamePattern.hasMatch(name)) throw UnsafeDeliveryPath(name);
}

Future<Directory> _requireCanonical(Directory directory) async {
  final canonical = await canonicalDirectory(directory);
  final absolute = p.normalize(directory.absolute.path);
  if (!_samePath(canonical.path, absolute))
    throw UnsafeDeliveryPath(directory.path);
  return canonical;
}

Future<Directory> _openParent(
  Directory root,
  List<String> parts,
  String relative,
) async {
  var current = root;
  for (final part in parts) {
    final path = p.join(current.path, part);
    final type = await _type(path);
    if (type != FileSystemEntityType.directory)
      throw UnsafeDeliveryPath(relative);
    await _assertLevel(path, type, relative);
    current = Directory(path);
  }
  return current;
}

Future<void> _assertParentSafe(Directory parent, String relative) async {
  final canonical = await canonicalDirectory(parent);
  if (!_samePath(canonical.path, parent.path))
    throw UnsafeDeliveryPath(relative);
}

Future<void> _assertLevel(
  String path,
  FileSystemEntityType type,
  String relative,
) async {
  if (type != FileSystemEntityType.file &&
      type != FileSystemEntityType.directory) {
    throw UnsafeDeliveryPath(relative);
  }
  final canonical = await _canonicalPathOf(path, type);
  if (!_samePath(canonical, path)) throw UnsafeDeliveryPath(relative);
}

Future<String> _canonicalPathOf(String path, FileSystemEntityType type) =>
    type == FileSystemEntityType.directory
    ? Directory(path).resolveSymbolicLinks()
    : File(path).resolveSymbolicLinks();

Future<File> _requireRegularFile(File file, String context) async {
  if (await _type(file.absolute.path) != FileSystemEntityType.file) {
    throw UnsafeDeliveryPath(context);
  }
  return File(p.normalize(file.absolute.path));
}

bool get _caseInsensitive => Platform.isWindows || Platform.isMacOS;

String _identityKey(String path) {
  final normalized = p.normalize(path);
  return _caseInsensitive ? normalized.toLowerCase() : normalized;
}

bool _samePath(String a, String b) => _identityKey(a) == _identityKey(b);

bool _isWithin(String root, String child) {
  final r = _identityKey(root);
  final c = _identityKey(child);
  if (r == c) return true;
  final prefix = r.endsWith(p.separator) ? r : '$r${p.separator}';
  return c.startsWith(prefix);
}
