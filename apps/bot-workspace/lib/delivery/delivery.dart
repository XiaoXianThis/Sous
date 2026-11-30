import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:math';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:path/path.dart' as p;

import 'application_plan.dart';
import 'delivery_tree.dart';

export 'delivery_tree.dart' show UnsafeDeliveryPath;

enum DeliveryChangeKind { added, modified, deleted }

enum DeliveryApplyState { pending, interrupted, conflict, applied }

final class DeliveryChange {
  const DeliveryChange._(
    this.path,
    this.kind,
    this.isDirectory,
    this.before,
    this.after,
  );

  final String path;
  final DeliveryChangeKind kind;
  final bool isDirectory;
  final Uint8List? before;
  final Uint8List? after;
}

final class DeliveryReview {
  DeliveryReview._(this.workId, List<DeliveryChange> changes)
    : changes = List.unmodifiable(changes);

  final String workId;
  final List<DeliveryChange> changes;
}

final class DeliveryApplyResult {
  DeliveryApplyResult._(
    this.state,
    Iterable<String> applied,
    Iterable<String> remaining,
    Iterable<String> conflicts,
    this._checkpoint,
  ) : appliedPaths = List.unmodifiable(applied),
      remainingPaths = List.unmodifiable(remaining),
      conflictPaths = List.unmodifiable(conflicts);

  final DeliveryApplyState state;
  final List<String> appliedPaths;

  /// Distinct paths in the remaining mutation plan, in application order.
  final List<String> remainingPaths;
  final List<String> conflictPaths;
  final _Checkpoint? _checkpoint;
}

/// The application changed since it was inspected. No writes were attempted.
final class DeliveryApplicationChanged implements Exception {
  const DeliveryApplicationChanged(this.current);

  final DeliveryApplyResult current;
}

/// Delivery files live in private app storage, not in the project or runtime cwd.
/// Only [applyDelivery] can write to the project. Its caller owns user consent.
final class DeliveryService {
  DeliveryService(this.storageRoot);

  final Directory storageRoot;

  static final _queue = <String, Future<void>>{};

  /// Enrolls the project as it is now and returns the independent mutable cwd.
  /// A work ID with an existing copy must be opened, never silently re-enrolled.
  Future<Directory> createWorkspace({
    required String workId,
    required Directory project,
  }) => _enrollWorkspace(workId, project, reuse: false);

  /// Creates a copy only if no workspace exists for this item. An existing
  /// copy is verified and reopened without replacing its working files.
  /// Passing a persisted [expectedCopyPath] makes this reopen-only.
  Future<Directory> ensureWorkspace({
    required String workId,
    required Directory project,
    String? expectedCopyPath,
  }) => _enrollWorkspace(
    workId,
    project,
    reuse: true,
    expectedCopyPath: expectedCopyPath,
  );

  Future<Directory> _enrollWorkspace(
    String workId,
    Directory project, {
    required bool reuse,
    String? expectedCopyPath,
  }) async {
    final key = _workKey(workId);
    final source = await canonicalDirectory(project);
    if (_isGitPath(project.path) || _isGitPath(source.path)) {
      throw UnsafeDeliveryPath(project.path);
    }
    final location = await _storageLocation();
    if (_overlap(source.path, location.path)) {
      throw ArgumentError('Project and delivery storage must not overlap.');
    }
    final work = Directory(p.join(location.path, key));
    final copyPath = p.join(work.path, 'workspace');
    if (expectedCopyPath != null &&
        (!p.isAbsolute(expectedCopyPath) ||
            !p.equals(expectedCopyPath, copyPath))) {
      throw StateError('The recorded working copy does not match $workId.');
    }
    return _serialized(work.path, () async {
      if (await _type(work.path) != FileSystemEntityType.notFound) {
        if (!reuse) {
          throw StateError('A delivery workspace already exists for $workId.');
        }
        return _openWorkspace(
          await _unchangedDirectory(work),
          workId,
          expectedSource: source,
        );
      }
      if (expectedCopyPath != null) {
        throw StateError('The recorded working copy is missing for $workId.');
      }
      await location.create(recursive: true);
      final storage = await _unchangedDirectory(location);
      final pending = await storage.createTemp('.workspace-');
      try {
        final baseline = Directory(p.join(pending.path, 'baseline'));
        final entries = await snapshotTree(source, copyTo: baseline);
        // Copy the frozen baseline, not the changing project a second time.
        await snapshotTree(
          baseline,
          copyTo: Directory(p.join(pending.path, 'workspace')),
        );
        await _writeJson(File(p.join(pending.path, 'workspace.json')), {
          'workId': workId,
          'project': source.path,
          'entries': _encodeTree(entries),
        });
        await pending.rename(work.path);
      } finally {
        await _discardTemp(pending);
      }
      return _directory(work, 'workspace');
    });
  }

  Future<Directory> openWorkspace(String workId) =>
      _inWorkspace(workId, (work) => _openWorkspace(work, workId));

  Future<Directory> _openWorkspace(
    Directory work,
    String workId, {
    Directory? expectedSource,
  }) async {
    final original = await _readWorkspace(work, workId);
    if (expectedSource != null &&
        !p.equals(expectedSource.path, original.project.path)) {
      throw StateError(
        'The working copy belongs to a different project: $workId.',
      );
    }
    final workspace = await _directory(work, 'workspace');
    final baseline = await _directory(work, 'baseline');
    // The workspace can contain legitimate edits, but the baseline is frozen.
    final actual = await snapshotTree(baseline);
    if (actual.length != original.baseline.length ||
        original.baseline.entries.any((entry) => actual[entry.key] != entry.value)) {
      throw FormatException(
        'The working copy baseline is incomplete or damaged: $workId.',
      );
    }
    return workspace;
  }

  /// Freezes the result before exposing the review; subsequent edits to the cwd
  /// cannot change what the user is reviewing or what application will write.
  Future<DeliveryReview> prepareDelivery(String workId) =>
      _inWorkspace(workId, (work) async {
        final original = await _readWorkspace(work, workId);
        final prepared = Directory(p.join(work.path, 'prepared'));
        if (await _type(prepared.path) == FileSystemEntityType.notFound) {
          final pending = await work.createTemp('.prepare-');
          try {
            final entries = await snapshotTree(
              await _directory(work, 'workspace'),
              copyTo: Directory(p.join(pending.path, 'tree')),
            );
            await _writeJson(
              File(p.join(pending.path, 'result.json')),
              _encodeTree(entries),
            );
            await pending.rename(prepared.path);
          } finally {
            await _discardTemp(pending);
          }
        }
        return _readReview(workId, work, await _readPrepared(work, original));
      });

  Future<DeliveryReview> readDelivery(String workId) =>
      _inWorkspace(workId, (work) async {
        final prepared = await _readPrepared(
          work,
          await _readWorkspace(work, workId),
        );
        return _readReview(workId, work, prepared);
      });

  /// Observes on-disk state without replaying, clearing, or confirming anything.
  Future<DeliveryApplyResult> inspectApplication(String workId) =>
      _inWorkspace(workId, (work) async {
        final prepared = await _readPrepared(
          work,
          await _readWorkspace(work, workId),
        );
        return (await _inspect(work, prepared)).result;
      });

  /// Applies a reviewed delivery after explicit user confirmation, including a
  /// separate confirmation to resume interrupted work. The whole remaining plan
  /// is preflighted before the first write; a durable intent precedes each step.
  /// Pass a previous [inspectApplication] result as [expected] to require that
  /// exact checkpoint. A mismatch throws [DeliveryApplicationChanged] before
  /// cleaning any scratch files or applying any changes.
  Future<DeliveryApplyResult> applyDelivery(
    String workId, {
    DeliveryApplyResult? expected,
  }) => _inWorkspace(
    workId,
    (work) => _serialized('', () async {
      final prepared = await _readPrepared(
        work,
        await _readWorkspace(work, workId),
      );
      final check = await _inspect(work, prepared);
      if (expected != null && !_matchesInspection(expected, check.result)) {
        throw DeliveryApplicationChanged(check.result);
      }
      if (check.result.state == DeliveryApplyState.applied ||
          check.result.state == DeliveryApplyState.conflict) {
        return check.result;
      }
      final project = prepared.project;
      final plan = prepared.plan;
      final journal = File(p.join(work.path, 'application.json'));
      final scratch = check.scratch;
      if (scratch != null) {
        try {
          await discardApplicationScratch(project, scratch.path, scratch.name);
        } on UnsafeDeliveryPath {
          return _result(plan, check.completed, DeliveryApplyState.conflict, [
            scratch.path,
          ]);
        }
      }
      for (var index = check.completed; index < plan.length; index++) {
        final step = plan[index];
        final content = step.desired?.digest == null
            ? null
            : await locateTreeFile(prepared.tree, step.path);
        final scratchName = content == null ? null : _newScratchName();
        await _saveJournal(
          journal,
          index,
          inFlight: true,
          scratchName: scratchName,
        );
        try {
          await mutateTreeEntry(
            project,
            step.path,
            expected: step.expected,
            desired: step.desired,
            content: content,
            scratchName: scratchName,
          );
        } on UnsafeDeliveryPath {
          // A path can change after preflight. Keep the intent for recovery.
          return _result(plan, index, DeliveryApplyState.conflict, [step.path]);
        }
        await _saveJournal(journal, index + 1);
      }
      final conflicts = await _findConflicts(project, plan, plan.length);
      if (conflicts.isNotEmpty) {
        return _result(
          plan,
          plan.length,
          DeliveryApplyState.conflict,
          conflicts,
        );
      }
      await _saveJournal(journal, plan.length, finished: true);
      return _result(plan, plan.length, DeliveryApplyState.applied);
    }),
  );

  Future<T> _inWorkspace<T>(
    String workId,
    Future<T> Function(Directory) action,
  ) async {
    final key = _workKey(workId);
    final storage = await canonicalDirectory(storageRoot);
    final workPath = Directory(p.join(storage.path, key));
    return _serialized(
      workPath.path,
      () async => action(await _unchangedDirectory(workPath)),
    );
  }

  // Resolve existing ancestors without creating any directories, so initial
  // overlap checks also catch aliased locations and nonexistent storage roots.
  Future<Directory> _storageLocation() async {
    var ancestor = p.normalize(p.absolute(storageRoot.path));
    final tail = <String>[];
    while (await _type(ancestor) == FileSystemEntityType.notFound) {
      tail.add(p.basename(ancestor));
      final parent = p.dirname(ancestor);
      if (parent == ancestor) throw UnsafeDeliveryPath(ancestor);
      ancestor = parent;
    }
    final existing = await canonicalDirectory(Directory(ancestor));
    return Directory(p.joinAll([existing.path, ...tail.reversed]));
  }

  static Future<T> _serialized<T>(
    String key,
    Future<T> Function() action,
  ) async {
    if (Platform.isWindows) key = key.toLowerCase();
    final previous = _queue[key];
    final gate = Completer<void>();
    _queue[key] = gate.future;
    try {
      if (previous != null) await previous;
      return await action();
    } finally {
      if (identical(_queue[key], gate.future)) _queue.remove(key);
      gate.complete();
    }
  }
}

typedef _Workspace = ({Directory project, Map<String, TreeEntry> baseline});
typedef _Prepared = ({Directory project, Directory tree, List<ApplyStep> plan});
typedef _Scratch = ({String path, String name});
typedef _Inspection = ({
  int completed,
  DeliveryApplyResult result,
  _Scratch? scratch,
});
typedef _Checkpoint = ({
  String workspace,
  int completed,
  ({int completed, bool inFlight, bool finished, String? scratchName})? journal,
});

bool _matchesInspection(
  DeliveryApplyResult expected,
  DeliveryApplyResult current,
) =>
    expected._checkpoint != null &&
    expected._checkpoint == current._checkpoint &&
    expected.state == current.state &&
    _samePaths(expected.appliedPaths, current.appliedPaths) &&
    _samePaths(expected.remainingPaths, current.remainingPaths) &&
    _samePaths(expected.conflictPaths, current.conflictPaths);

bool _samePaths(List<String> a, List<String> b) {
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}

Future<_Workspace> _readWorkspace(Directory work, String workId) async {
  final json = await _readJson(work, 'workspace.json');
  if (json['workId'] != workId ||
      json['project'] is! String ||
      !p.isAbsolute(json['project'] as String)) {
    throw const FormatException('Invalid delivery workspace record');
  }
  final project = Directory(json['project'] as String);
  if (_isGitPath(project.path)) throw UnsafeDeliveryPath(project.path);
  if (_overlap(project.path, p.dirname(work.path))) {
    throw const FormatException('Project and delivery storage overlap');
  }
  return (project: project, baseline: _decodeTree(json['entries']));
}

Future<_Prepared> _readPrepared(Directory work, _Workspace workspace) async {
  final prepared = await _directory(work, 'prepared');
  final result = _decodeTree(await _readJson(prepared, 'result.json'));
  return (
    project: workspace.project,
    tree: await _directory(prepared, 'tree'),
    plan: buildApplicationPlan(workspace.baseline, result),
  );
}

Future<DeliveryReview> _readReview(
  String workId,
  Directory work,
  _Prepared delivery,
) async {
  final baseline = await _directory(work, 'baseline');
  final changes = <DeliveryChange>[];
  for (final step in delivery.plan) {
    final kind = step.expected == null
        ? DeliveryChangeKind.added
        : step.desired == null
        ? DeliveryChangeKind.deleted
        : DeliveryChangeKind.modified;
    changes.add(
      DeliveryChange._(
        step.path,
        kind,
        (step.desired ?? step.expected)!.isDirectory,
        await _readContent(baseline, step.path, step.expected?.digest),
        await _readContent(delivery.tree, step.path, step.desired?.digest),
      ),
    );
  }
  return DeliveryReview._(workId, changes);
}

Future<Uint8List?> _readContent(
  Directory root,
  String path,
  String? digest,
) async {
  if (digest == null) return null;
  final bytes = await (await locateTreeFile(root, path)).readAsBytes();
  if (sha256.convert(bytes).toString() != digest) {
    throw StateError('Delivery snapshot changed for $path.');
  }
  return bytes.asUnmodifiableView();
}

Future<_Inspection> _inspect(Directory work, _Prepared delivery) async {
  final plan = delivery.plan;
  final path = p.join(work.path, 'application.json');
  final started = await _type(path) != FileSystemEntityType.notFound;
  var completed = 0;
  var inFlight = false;
  _Scratch? scratch;
  ({int completed, bool inFlight, bool finished, String? scratchName})? journal;
  _Inspection inspection(
    DeliveryApplyState state, [
    List<String> conflicts = const [],
  ]) => (
    completed: completed,
    scratch: scratch,
    result: _result(plan, completed, state, conflicts, (
      workspace: work.path,
      completed: completed,
      journal: journal,
    )),
  );
  if (started) {
    final json = await _readJson(work, 'application.json');
    final count = json['completed'];
    final pending = json['inFlight'];
    final finished = json['finished'];
    final scratchName = json['scratchName'];
    if (count is! int ||
        count < 0 ||
        count > plan.length ||
        pending is! bool ||
        finished is! bool ||
        pending && count == plan.length ||
        finished && (pending || count != plan.length) ||
        scratchName != null &&
            (scratchName is! String ||
                !_scratchPattern.hasMatch(scratchName) ||
                !pending ||
                plan[count].desired?.digest == null)) {
      throw const FormatException('Invalid delivery application journal');
    }
    journal = (
      completed: count,
      inFlight: pending,
      finished: finished,
      scratchName: scratchName as String?,
    );
    completed = count;
    inFlight = pending;
    if (scratchName is String) {
      scratch = (path: plan[completed].path, name: scratchName);
    }
    if (finished) return inspection(DeliveryApplyState.applied);
  }
  final project = delivery.project;
  if (inFlight) {
    try {
      await _unchangedDirectory(project);
    } on UnsafeDeliveryPath {
      return inspection(DeliveryApplyState.conflict, ['.']);
    }
    final step = plan[completed];
    // Only a durable intent permits matching the desired state to recover an
    // unacknowledged write. An untouched project is always checked against baseline.
    try {
      if (await readTreeEntry(project, step.path) == step.desired) completed++;
    } on UnsafeDeliveryPath {
      return inspection(DeliveryApplyState.conflict, [step.path]);
    }
  }
  final conflicts = await _findConflicts(project, plan, completed);
  return inspection(
    conflicts.isNotEmpty
        ? DeliveryApplyState.conflict
        : started
        ? DeliveryApplyState.interrupted
        : DeliveryApplyState.pending,
    conflicts,
  );
}

Future<List<String>> _findConflicts(
  Directory root,
  List<ApplyStep> plan,
  int completed,
) async {
  final expected = applicationStateAt(plan, completed);
  final conflicts = <String>{};
  try {
    await _unchangedDirectory(root);
  } on UnsafeDeliveryPath {
    return ['.'];
  }
  final ancestors = <String>{};
  for (final entry in expected.entries) {
    try {
      if (await readTreeEntry(root, entry.key) != entry.value)
        conflicts.add(entry.key);
    } on UnsafeDeliveryPath {
      conflicts.add(entry.key);
    }
    var slash = entry.key.lastIndexOf('/');
    while (slash != -1) {
      final parent = entry.key.substring(0, slash);
      if (!ancestors.add(parent)) break;
      if (!expected.containsKey(parent)) {
        try {
          if ((await readTreeEntry(root, parent))?.isDirectory != true)
            conflicts.add(parent);
        } on UnsafeDeliveryPath {
          conflicts.add(parent);
        }
      }
      slash = parent.lastIndexOf('/');
    }
  }
  for (final path in removalCandidates(plan, completed)) {
    if (expected[path]?.isDirectory != true || conflicts.contains(path))
      continue;
    try {
      for (final child in await readTreeChildren(root, path)) {
        final childPath = '$path/$child';
        if (expected[childPath] == null) conflicts.add(childPath);
      }
    } on UnsafeDeliveryPath {
      conflicts.add(path);
    }
  }
  return conflicts.toList()..sort();
}

DeliveryApplyResult _result(
  List<ApplyStep> plan,
  int completed,
  DeliveryApplyState state, [
  Iterable<String> conflicts = const [],
  _Checkpoint? checkpoint,
]) {
  // A type replacement has two steps, but is not yet an applied path if its
  // removal finished and the replacement has not been created.
  final applied = <String>{for (var i = 0; i < completed; i++) plan[i].path};
  final remaining = <String>{
    for (var i = completed; i < plan.length; i++) plan[i].path,
  };
  applied.removeAll(remaining);
  return DeliveryApplyResult._(
    state,
    applied,
    remaining,
    conflicts,
    checkpoint,
  );
}

Future<void> _saveJournal(
  File journal,
  int completed, {
  bool inFlight = false,
  bool finished = false,
  String? scratchName,
}) async {
  final temp = await journal.parent.createTemp('.journal-');
  try {
    final next = File(p.join(temp.path, 'record.json'));
    await _writeJson(next, {
      'completed': completed,
      'inFlight': inFlight,
      'finished': finished,
      if (scratchName != null) 'scratchName': scratchName,
    });
    await next.rename(journal.path);
  } finally {
    await _discardTemp(temp);
  }
}

final _scratchPattern = RegExp(r'^\.bot-workspace-[0-9a-f]{32}$');

String _newScratchName() {
  final random = Random.secure();
  final value = List.generate(16, (_) => random.nextInt(256));
  return '.bot-workspace-${value.map((v) => v.toRadixString(16).padLeft(2, '0')).join()}';
}

String _workKey(String workId) {
  if (workId.isEmpty)
    throw ArgumentError.value(workId, 'workId', 'Must be nonempty');
  return sha256.convert(utf8.encode(workId)).toString();
}

Map<String, String?> _encodeTree(Map<String, TreeEntry> entries) =>
    entries.map((path, entry) => MapEntry(path, entry.digest));

Map<String, TreeEntry> _decodeTree(Object? json) {
  if (json is! Map<String, dynamic>)
    throw const FormatException('Invalid delivery snapshot');
  return json.map((path, digest) {
    if (path.isEmpty)
      throw const FormatException('Invalid delivery snapshot root');
    validateTreePath(path);
    if (digest == null) return MapEntry(path, const TreeEntry.directory());
    if (digest is! String || !_digest.hasMatch(digest)) {
      throw const FormatException('Invalid delivery snapshot digest');
    }
    return MapEntry(path, TreeEntry.file(digest));
  });
}

final _digest = RegExp(r'^[0-9a-f]{64}$');

Future<Directory> _directory(Directory parent, String child) =>
    _unchangedDirectory(Directory(p.join(parent.path, child)));

Future<Directory> _unchangedDirectory(Directory input) async {
  final resolved = await canonicalDirectory(input);
  if (!p.equals(p.absolute(input.path), resolved.path))
    throw UnsafeDeliveryPath(input.path);
  return resolved;
}

bool _isGitPath(String path) =>
    p.split(p.normalize(path)).any(isGitMetadataName);

bool _overlap(String a, String b) {
  // APFS can be case insensitive even though package:path uses POSIX syntax.
  if (Platform.isMacOS) {
    a = a.toLowerCase();
    b = b.toLowerCase();
  }
  return p.equals(a, b) || p.isWithin(a, b) || p.isWithin(b, a);
}

Future<FileSystemEntityType> _type(String path) =>
    FileSystemEntity.type(path, followLinks: false);

Future<Map<String, dynamic>> _readJson(Directory directory, String name) async {
  final file = await locateTreeFile(directory, name);
  final json = jsonDecode(await file.readAsString());
  if (json is! Map<String, dynamic>)
    throw FormatException('Invalid delivery record: $name');
  return json;
}

Future<void> _writeJson(File file, Object? data) =>
    file.writeAsString(jsonEncode(data), flush: true);

Future<void> _discardTemp(Directory temp) async {
  if (await _type(temp.path) == FileSystemEntityType.directory) {
    await temp.delete(recursive: true);
  }
}
