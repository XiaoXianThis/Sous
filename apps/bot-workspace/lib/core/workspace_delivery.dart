/// Controller-side bridge between product delivery records and the
/// filesystem-backed [svc.DeliveryService].
///
/// Only [apply] and [continueApplication] delegate writes to the project; every
/// other method reads or stages in private app storage. Statuses and paths are
/// translated into the immutable records in `workspace_models.dart`;
/// UTC/persistence stays with the controller that owns these records.
///
/// Source: work/specs/bot-workspace/design.md lines 33-35;
/// work/specs/bot-workspace/requirements.md lines 21-23.
library;

import 'dart:io';

import 'package:path/path.dart' as p;

import '../delivery/delivery.dart' as svc;

import 'workspace_models.dart';

/// A read-only application snapshot that is safe to show before asking for
/// user consent.
///
/// The authoritative service result stays private: only this bridge can hand
/// it back as the exact checkpoint for a separate continuation confirmation.
/// All path lists are immutable.
final class DeliveryApplicationCheck {
  DeliveryApplicationCheck._(
    this.deliveryId,
    this.status,
    this.appliedPaths,
    this.remainingPaths,
    this.conflictPaths,
    this.canContinue,
    this._expected,
  );

  final String deliveryId;
  final DeliveryStatus status;
  final List<String> appliedPaths;
  final List<String> remainingPaths;
  final List<String> conflictPaths;

  /// True only for an interrupted state that was just inspected. A stale or
  /// read-only observation never grants continuation without a fresh inspect.
  final bool canContinue;

  /// The inspected checkpoint; never exposed to callers, and absent on an
  /// unknown, stale or read-only observation.
  final svc.DeliveryApplyResult? _expected;
}

final class WorkspaceDelivery {
  WorkspaceDelivery(Directory appData)
    : _service = svc.DeliveryService(
        Directory(p.join(appData.path, 'delivery')),
      );

  final svc.DeliveryService _service;

  /// Creates the independent working copy for [itemId] from [projectPath].
  Future<Directory> createCopy(String itemId, String projectPath) =>
      _service.createWorkspace(workId: itemId, project: Directory(projectPath));

  /// Reuses the same item's authenticated project copy on a startup retry.
  Future<Directory> ensureCopy(
    String itemId,
    String projectPath, {
    String? expectedCopyPath,
  }) => _service.ensureWorkspace(
    workId: itemId,
    project: Directory(projectPath),
    expectedCopyPath: expectedCopyPath,
  );

  /// Freezes the reviewed result and records its verification evidence.
  /// An empty [verification] list is not a deliverable.
  Future<Delivery> stage(
    WorkItem item, {
    required String summary,
    required List<String> verification,
  }) async {
    if (verification.isEmpty ||
        verification.every((step) => step.trim().isEmpty)) {
      throw ArgumentError.value(
        verification,
        'verification',
        'A delivery must record how the result was verified.',
      );
    }
    final review = await _service.prepareDelivery(item.id);
    return Delivery(
      id: item.id,
      itemId: item.id,
      summary: summary,
      verification: List<String>.unmodifiable(verification),
      changes: review.changes.map(_translateChange).toList(growable: false),
      status: DeliveryStatus.pending,
    );
  }

  /// Returns the stored before/after evidence for one reviewed path.
  /// [kind] disambiguates paths changed in both directions (delete + create).
  Future<DeliveryDiff> diff(
    String deliveryId,
    String path, {
    ChangeKind? kind,
  }) async {
    final review = await _service.readDelivery(deliveryId);
    for (final change in review.changes) {
      if (change.path == path &&
          (kind == null || _toServiceKind(kind) == change.kind)) {
        return DeliveryDiff(
          path: change.path,
          kind: _fromServiceKind(change.kind),
          before: change.before,
          after: change.after,
          isDirectory: change.isDirectory,
        );
      }
    }
    final suffix = kind == null ? '' : ' with kind ${kind.name}';
    throw StateError('No change for "$path" in delivery "$deliveryId"$suffix.');
  }

  /// Observes the project without replaying or confirming any application.
  Future<({Delivery delivery, DeliveryApplicationCheck check})>
  inspectApplication(Delivery delivery) async {
    final result = await _service.inspectApplication(delivery.id);
    return _observed(delivery, result);
  }

  /// Applies a reviewed delivery after the caller has obtained user consent.
  ///
  /// A fresh read-only check runs first: only a pending delivery is written,
  /// with that check as the required checkpoint. An interrupted, applied or
  /// conflicting delivery is only reported; resuming is a separate consent and
  /// goes through [continueApplication].
  Future<Delivery> apply(Delivery delivery) async {
    final inspected = await _service.inspectApplication(delivery.id);
    if (inspected.state != svc.DeliveryApplyState.pending) {
      return _observed(delivery, inspected, readOnly: true).delivery;
    }
    try {
      final result = await _service.applyDelivery(
        delivery.id,
        expected: inspected,
      );
      return _observed(delivery, result).delivery;
    } on svc.DeliveryApplicationChanged catch (error) {
      return _observed(delivery, error.current, stale: true).delivery;
    }
  }

  /// Resumes an interrupted application with the exact inspected checkpoint.
  /// A changed application is reported, never retried or blindly replayed.
  Future<({Delivery delivery, DeliveryApplicationCheck check})>
  continueApplication(
    Delivery delivery,
    DeliveryApplicationCheck expected,
  ) async {
    final checkpoint = expected._expected;
    if (checkpoint == null || !expected.canContinue) {
      throw StateError('应用进度已变更，请重新核对后确认。');
    }
    try {
      final result = await _service.applyDelivery(
        delivery.id,
        expected: checkpoint,
      );
      return _observed(delivery, result);
    } on svc.DeliveryApplicationChanged catch (error) {
      return _observed(delivery, error.current, stale: true);
    }
  }

  /// Snapshot the controller keeps when an inspection itself fails: nothing is
  /// known about the project, so continuation is never offered.
  DeliveryApplicationCheck unknownApplication(Delivery delivery) =>
      DeliveryApplicationCheck._(
        delivery.id,
        DeliveryStatus.uncertain,
        const <String>[],
        const <String>[],
        const <String>[],
        false,
        null,
      );

  ({Delivery delivery, DeliveryApplicationCheck check}) _observed(
    Delivery delivery,
    svc.DeliveryApplyResult result, {
    bool stale = false,
    bool readOnly = false,
  }) {
    final interrupted = result.state == svc.DeliveryApplyState.interrupted;
    final status = _fromServiceState(result.state);
    final canContinue = interrupted && !stale && !readOnly;
    String? prefix;
    if (stale && interrupted) {
      prefix = '应用进度已变更，请重新核对后再单独确认继续。';
    } else if (readOnly) {
      prefix = '仅核对应用状态，未重新写入项目。';
    }
    final paths = _describePaths(result);
    final detail = prefix == null
        ? paths
        : paths == null
        ? prefix
        : '$prefix\n$paths';
    return (
      delivery: delivery.copyWith(status: status, detail: detail),
      check: DeliveryApplicationCheck._(
        delivery.id,
        status,
        result.appliedPaths,
        result.remainingPaths,
        result.conflictPaths,
        canContinue,
        canContinue ? result : null,
      ),
    );
  }
}

DeliveryChange _translateChange(svc.DeliveryChange change) =>
    DeliveryChange(path: change.path, kind: _fromServiceKind(change.kind));

ChangeKind _fromServiceKind(svc.DeliveryChangeKind kind) => switch (kind) {
  svc.DeliveryChangeKind.added => ChangeKind.added,
  svc.DeliveryChangeKind.modified => ChangeKind.modified,
  svc.DeliveryChangeKind.deleted => ChangeKind.deleted,
};

svc.DeliveryChangeKind _toServiceKind(ChangeKind kind) => switch (kind) {
  ChangeKind.added => svc.DeliveryChangeKind.added,
  ChangeKind.modified => svc.DeliveryChangeKind.modified,
  ChangeKind.deleted => svc.DeliveryChangeKind.deleted,
};

DeliveryStatus _fromServiceState(
  svc.DeliveryApplyState state,
) => switch (state) {
  svc.DeliveryApplyState.pending => DeliveryStatus.pending,
  // An interrupted application has an unknown outcome: never call it applied.
  svc.DeliveryApplyState.interrupted => DeliveryStatus.uncertain,
  svc.DeliveryApplyState.conflict => DeliveryStatus.conflict,
  svc.DeliveryApplyState.applied => DeliveryStatus.applied,
};

String? _describePaths(svc.DeliveryApplyResult result) {
  final lines = <String>[];
  if (result.conflictPaths.isNotEmpty) {
    lines.add('冲突路径：${result.conflictPaths.join('、')}');
  }
  if (result.appliedPaths.isNotEmpty) {
    lines.add('已写入路径：${result.appliedPaths.join('、')}');
  }
  return lines.isEmpty ? null : lines.join('\n');
}
