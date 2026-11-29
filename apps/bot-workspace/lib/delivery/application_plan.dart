import 'delivery_tree.dart';

/// One ordered mutation in an application plan.
///
/// [expected] is the precondition entry (`null` means the path must be
/// absent); [desired] is the postcondition entry (`null` means the path must
/// be absent after the step). A step with a `null` [desired] is a removal;
/// every other step is a write (replacement or creation).
final class ApplyStep {
  const ApplyStep(this.path, this.expected, this.desired);

  final String path;
  final TreeEntry? expected, desired;
}

/// Build a deterministic, ordered plan that turns [baseline] into [result].
///
/// Unchanged paths produce no step. A modified entry produces a single
/// replacement; a type change (file <-> directory) produces a delete followed
/// by a create on the same logical path. Removals come first, sorted by depth
/// descending then lexically; writes and creations follow, sorted by depth
/// ascending then lexically so a parent is created before its children.
List<ApplyStep> buildApplicationPlan(
  Map<String, TreeEntry> baseline,
  Map<String, TreeEntry> result,
) {
  final removals = <ApplyStep>[];
  final writes = <ApplyStep>[];

  final paths = <String>{...baseline.keys, ...result.keys};
  for (final path in paths) {
    final before = baseline[path];
    final after = result[path];

    if (before == null && after == null) continue;
    if (before != null && after != null && before == after) continue;

    if (before == null) {
      // Absent -> present: creation.
      writes.add(ApplyStep(path, null, after));
    } else if (after == null) {
      // Present -> absent: removal.
      removals.add(ApplyStep(path, before, null));
    } else if (before.isDirectory != after.isDirectory) {
      // Type change: delete the old entry, then create the new one.
      removals.add(ApplyStep(path, before, null));
      writes.add(ApplyStep(path, null, after));
    } else {
      // Same type, different value: one in-place replacement.
      writes.add(ApplyStep(path, before, after));
    }
  }

  int depth(String path) =>
      path.split('/').where((part) => part.isNotEmpty).length;

  removals.sort((a, b) {
    final byDepth = depth(b.path).compareTo(depth(a.path));
    return byDepth != 0 ? byDepth : a.path.compareTo(b.path);
  });
  writes.sort((a, b) {
    final byDepth = depth(a.path).compareTo(depth(b.path));
    return byDepth != 0 ? byDepth : a.path.compareTo(b.path);
  });

  return <ApplyStep>[...removals, ...writes];
}

/// Expected entry for every path affected by [plan] after exactly the first
/// [completed] steps have been applied.
///
/// Each affected path starts at the [ApplyStep.expected] of its first step
/// (its baseline state); applying a step advances that path to the step's
/// [ApplyStep.desired]. A `null` value means the path is expected to be
/// absent. The result can be used to verify on-disk state before each write.
Map<String, TreeEntry?> applicationStateAt(
  List<ApplyStep> plan,
  int completed,
) {
  final state = <String, TreeEntry?>{};

  for (final step in plan) {
    state.putIfAbsent(step.path, () => step.expected);
  }

  final n = completed.clamp(0, plan.length).toInt();
  for (var i = 0; i < n; i++) {
    final step = plan[i];
    state[step.path] = step.desired;
  }

  return state;
}

/// Distinct paths of pending steps in [plan] whose operation deletes a
/// directory.
///
/// A step deletes a directory when it is a removal (`desired == null`) whose
/// precondition is a directory entry. The set lets a caller detect untracked
/// children inside those directories before any application writes occur.
Set<String> removalCandidates(List<ApplyStep> plan, int completed) {
  final candidates = <String>{};

  final n = completed.clamp(0, plan.length).toInt();
  for (var i = n; i < plan.length; i++) {
    final step = plan[i];
    final expected = step.expected;
    if (step.desired == null && expected != null && expected.isDirectory) {
      candidates.add(step.path);
    }
  }

  return candidates;
}
