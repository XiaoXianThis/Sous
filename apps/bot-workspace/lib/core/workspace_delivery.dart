/// Controller-side bridge between product delivery records and the
/// filesystem-backed [delivery.DeliveryService].
///
/// Only [apply] delegates a write to the project; every other method reads or
/// stages in private app storage. Statuses and paths are translated into the
/// immutable records in `workspace_models.dart`; UTC/persistence stays with the
/// controller that owns these records.
///
/// Source: work/specs/bot-workspace/design.md lines 33-35;
/// work/specs/bot-workspace/requirements.md lines 21-23.
library;

import 'dart:io';

import 'package:path/path.dart' as p;

import '../delivery/delivery.dart' as delivery;

import 'workspace_models.dart';

final class WorkspaceDelivery {
  WorkspaceDelivery(Directory appData)
      : _service = delivery.DeliveryService(
          Directory(p.join(appData.path, 'delivery')),
        );

  final delivery.DeliveryService _service;

  /// Creates the independent working copy for [itemId] from [projectPath].
  Future<Directory> createCopy(String itemId, String projectPath) =>
      _service.createWorkspace(
        workId: itemId,
        project: Directory(projectPath),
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
  Future<Delivery> inspect(Delivery delivery) async {
    final result = await _service.inspectApplication(delivery.id);
    return delivery.copyWith(
      status: _fromServiceState(result.state),
      detail: _describePaths(result),
    );
  }

  /// Applies a reviewed delivery after the caller has obtained user consent.
  Future<Delivery> apply(Delivery delivery) async {
    final result = await _service.applyDelivery(delivery.id);
    return delivery.copyWith(
      status: _fromServiceState(result.state),
      detail: _describePaths(result),
    );
  }
}

DeliveryChange _translateChange(delivery.DeliveryChange change) =>
    DeliveryChange(
      path: change.path,
      kind: _fromServiceKind(change.kind),
    );

ChangeKind _fromServiceKind(delivery.DeliveryChangeKind kind) => switch (kind) {
      delivery.DeliveryChangeKind.added => ChangeKind.added,
      delivery.DeliveryChangeKind.modified => ChangeKind.modified,
      delivery.DeliveryChangeKind.deleted => ChangeKind.deleted,
    };

delivery.DeliveryChangeKind _toServiceKind(ChangeKind kind) => switch (kind) {
      ChangeKind.added => delivery.DeliveryChangeKind.added,
      ChangeKind.modified => delivery.DeliveryChangeKind.modified,
      ChangeKind.deleted => delivery.DeliveryChangeKind.deleted,
    };

DeliveryStatus _fromServiceState(delivery.DeliveryApplyState state) =>
    switch (state) {
      delivery.DeliveryApplyState.pending => DeliveryStatus.pending,
      // An interrupted application has an unknown outcome: never call it applied.
      delivery.DeliveryApplyState.interrupted => DeliveryStatus.uncertain,
      delivery.DeliveryApplyState.conflict => DeliveryStatus.conflict,
      delivery.DeliveryApplyState.applied => DeliveryStatus.applied,
    };

String? _describePaths(delivery.DeliveryApplyResult result) {
  final lines = <String>[];
  if (result.conflictPaths.isNotEmpty) {
    lines.add('Conflict paths: ${result.conflictPaths.join(', ')}');
  }
  if (result.appliedPaths.isNotEmpty) {
    lines.add('Applied paths: ${result.appliedPaths.join(', ')}');
  }
  return lines.isEmpty ? null : lines.join('\n');
}
