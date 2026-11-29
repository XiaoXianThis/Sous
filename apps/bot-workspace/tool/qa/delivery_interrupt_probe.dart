// Independent Windows QA for the durable delivery journal. Host-side,
// service-level fault injection only: a large first write widens the window
// between the persisted in-flight journal record and its source mutation, then
// THIS QA PROCESS KILLS ITS OWN CHILD with Process.kill() (Windows
// TerminateProcess). No production hook, model, desktop UI or installer is
// involved, no other process is enumerated or signalled.
//
// Run from apps/bot-workspace with the Flutter SDK Dart (>=3.13):
//   dart run tool/qa/delivery_interrupt_probe.dart --case after
//   dart run tool/qa/delivery_interrupt_probe.dart --case before
// All evidence is stdout JSON lines; no files are written in the checkout.
//
// `after`: real plan [delete obsolete.txt, add added.txt, modify modified.txt];
//          kill after completed=1 in-flight journal and the delete on disk.
// `before`: real plan [add added.txt, modify modified.txt]; kill while the
//          completed=0 in-flight journal precedes the first write.
//
// The probe asserts: interrupted (never silently applied), no automatic replay
// after the child is dead, and a SEPARATE checkpoint-bound explicit
// applyDelivery continuation that reaches the exact reviewed bytes.
// It deliberately does not depend on the in-flight bridge/controller API and
// does not claim a UI/native resume.

import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/delivery/delivery.dart' as svc;
import 'package:crypto/crypto.dart';
import 'package:path/path.dart' as p;

const workId = 'qa-journal-interrupt';
const modifiedOld = 'old modified\n';
const modifiedNew = 'new modified\n';
const stableText = 'stable\n';
const obsoleteText = 'obsolete\n';
const payloadBytes = 128 * 1024 * 1024;

final class QaFailure implements Exception {
  QaFailure(this.message);
  final String message;
  @override
  String toString() => message;
}

void check(bool ok, String message) {
  if (!ok) throw QaFailure(message);
}

void emit(String event, [Map<String, Object?> fields = const {}]) {
  stdout.writeln(jsonEncode(<String, Object?>{
    'event': event,
    'ts': DateTime.now().toUtc().toIso8601String(),
    ...fields,
  }));
}

Future<void> assertNoGitAncestor(Directory dir) async {
  var current = dir.absolute;
  while (true) {
    final type = await FileSystemEntity.type(
      p.join(current.path, '.git'),
      followLinks: false,
    );
    check(
      type == FileSystemEntityType.notFound,
      'QA fixture has a .git ancestor at ${current.path}',
    );
    final parent = Directory(current.parent.path);
    if (parent.path == current.path) break;
    current = parent;
  }
}

Future<String> writeLargePayload(File target) async {
  final sink = target.openWrite();
  final chunk = utf8.encode('QA_JOURNAL_INTERRUPT_PAYLOAD_0123456789abcdef' * 1400);
  var written = 0;
  while (written < payloadBytes) {
    final take = chunk.length < payloadBytes - written
        ? chunk.length
        : payloadBytes - written;
    sink.add(chunk.sublist(0, take));
    written += take;
  }
  await sink.flush();
  await sink.close();
  return sha256.convert(await target.readAsBytes()).toString();
}

Future<List<int>> readWithRetry(File file) async {
  Object? last;
  for (var attempt = 0; attempt < 30; attempt++) {
    try {
      return await file.readAsBytes();
    } catch (error) {
      last = error;
      await Future.delayed(const Duration(milliseconds: 100));
    }
  }
  throw QaFailure('file stayed locked after owned child death: '
      '${file.path}: $last');
}

Future<Map<String, String>> snapshot(Directory dir, [String prefix = '']) async {
  final result = <String, String>{};
  await for (final entity in dir.list(followLinks: false)) {
    final name = p.basename(entity.path);
    final relative = prefix.isEmpty ? name : '$prefix/$name';
    if (entity is Directory) {
      result.addAll(await snapshot(entity, relative));
    } else if (entity is File) {
      final bytes = await readWithRetry(entity);
      result[relative] = '${bytes.length}:${sha256.convert(bytes).toString()}';
    }
  }
  return result;
}

bool sameSnapshot(Map<String, String> a, Map<String, String> b) {
  if (a.length != b.length) return false;
  for (final entry in a.entries) {
    if (b[entry.key] != entry.value) return false;
  }
  return true;
}

Future<void> runChild(String rootPath, String caseName) async {
  final root = Directory(rootPath);
  final storage = Directory(p.join(root.path, 'delivery'));
  final project = Directory(p.join(root.path, 'project'));
  final service = svc.DeliveryService(storage);
  final cwd = await service.createWorkspace(workId: workId, project: project);

  final digest = await writeLargePayload(File(p.join(cwd.path, 'added.txt')));
  await File(p.join(cwd.path, 'modified.txt')).writeAsString(
    modifiedNew,
    flush: true,
  );
  if (caseName == 'after') {
    await File(p.join(cwd.path, 'obsolete.txt')).delete();
  }

  final review = await service.prepareDelivery(workId);
  emit('child_prepared', <String, Object?>{
    'case': caseName,
    'changes': review.changes
        .map((c) => <String, Object?>{'path': c.path, 'kind': c.kind.name})
        .toList(),
    'addedDigest': digest,
  });

  // Real delivery API. A kill here is not an injected exception or a stub.
  final result = await service.applyDelivery(workId);
  emit('child_apply_returned', <String, Object?>{
    'case': caseName,
    'state': result.state.name,
    'applied': result.appliedPaths,
  });
}

Future<void> runParent(String caseName) async {
  check(caseName == 'after' || caseName == 'before', 'unknown case $caseName');
  final root = await Directory.systemTemp.createTemp('botws-qa-journal-');
  final project = await Directory(p.join(root.path, 'project')).create();
  final storage = await Directory(p.join(root.path, 'delivery')).create();
  emit('fixture', <String, Object?>{
    'case': caseName,
    'os': Platform.operatingSystem,
    'fixture': root.path,
    'project': project.path,
    'storage': storage.path,
    'faultInjection':
        'owned child Process.kill() after journal-verified crash point; '
        'large payload widens the window; no production hook exists',
    'hostVsNative': 'host-side DeliveryService only, not desktop UI/native app',
  });
  Process? ownedChild;
  var childTerminated = false;

  try {
    await assertNoGitAncestor(root);
    await File(p.join(project.path, 'modified.txt')).writeAsString(
      modifiedOld,
      flush: true,
    );
    await File(p.join(project.path, 'stable.txt')).writeAsString(
      stableText,
      flush: true,
    );
    if (caseName == 'after') {
      await File(p.join(project.path, 'obsolete.txt')).writeAsString(
        obsoleteText,
        flush: true,
      );
    }

    final script = File(Platform.script.toFilePath()).absolute.path;
    final packageConfig = p.normalize(
      p.join(p.dirname(script), '..', '..', '.dart_tool', 'package_config.json'),
    );
    final child = await Process.start(
      Platform.resolvedExecutable,
      <String>[
        '--packages=$packageConfig',
        script,
        '--child',
        '--case',
        caseName,
        '--root',
        root.path,
      ],
      workingDirectory: p.dirname(script),
    );
    ownedChild = child;
    final childLines = <String>[];
    final stderr = StringBuffer();
    child.stdout
        .transform(utf8.decoder)
        .transform(const LineSplitter())
        .listen((line) {
          childLines.add(line);
          stdout.writeln('CHILD $line');
        });
    child.stderr.transform(utf8.decoder).listen(stderr.write);

    final journal = File(
      p.join(
        storage.path,
        sha256.convert(utf8.encode(workId)).toString(),
        'application.json',
      ),
    );
    Future<int> journalStamp() async {
      try {
        final stat = await journal.stat();
        return stat.size ^ stat.modified.microsecondsSinceEpoch;
      } catch (_) {
        return -1;
      }
    }

    Future<Map<String, dynamic>?> readJournal() async {
      for (var attempt = 0; attempt < 12; attempt++) {
        try {
          final decoded = jsonDecode(await journal.readAsString());
          return decoded is Map<String, dynamic> ? decoded : null;
        } catch (_) {
          // Windows rename can briefly fail while an observer holds a handle.
          await Future.delayed(const Duration(milliseconds: 20));
        }
      }
      return null;
    }


    Future<Map<String, dynamic>> waitJournal(
      bool Function(Map<String, dynamic>) predicate,
      String milestone,
    ) async {
      final deadline = DateTime.now().add(const Duration(seconds: 45));
      var lastStamp = -2;
      while (DateTime.now().isBefore(deadline)) {
        final stamp = await journalStamp();
        if (stamp != lastStamp) {
          lastStamp = stamp;
          final record = await readJournal();
          if (record != null && predicate(record)) return record;
        }
        await Future.delayed(const Duration(milliseconds: 10));
      }
      throw QaFailure(
        'deadline before $milestone; journal=${await readJournal()}; '
        'childEvents=$childLines; stderr=$stderr',
      );
    }

    final killPoint = caseName == 'after'
        ? await waitJournal(
            (j) =>
                j['inFlight'] == true &&
                j['completed'] == 1 &&
                j['scratchName'] is String,
            'completed=1 in-flight journal',
          )
        : await waitJournal(
            (j) =>
                j['inFlight'] == true &&
                j['completed'] == 0 &&
                j['scratchName'] is String,
            'completed=0 in-flight journal',
          );
    final killStamp = await journalStamp();

    if (caseName == 'after') {
      check(
        !await File(p.join(project.path, 'obsolete.txt')).exists(),
        'first source change (delete) not observed before kill',
      );
    } else {
      check(
        !await File(p.join(project.path, 'added.txt')).exists(),
        'first source write already happened before kill',
      );
    }

    // Kill only once the journal-owned scratch holds the complete reviewed
    // payload: this is the checkpoint production can safely continue from.
    final scratchName = killPoint['scratchName'] as String;
    final payload = File(p.join(project.path, scratchName, 'payload'));
    final payloadDeadline = DateTime.now().add(const Duration(seconds: 25));
    while (DateTime.now().isBefore(payloadDeadline)) {
      try {
        if (await payload.exists() && await payload.length() == payloadBytes) {
          break;
        }
      } catch (_) {
        // The copy may still be replacing a temporary file.
      }
      check(
        await journalStamp() == killStamp,
        'scratch checkpoint missed; journal advanced away from $killPoint',
      );
      await Future.delayed(const Duration(milliseconds: 2));
    }
    check(
      await payload.exists(),
      'deadline before full scratch payload was staged',
    );
    emit('scratch_checkpoint', <String, Object?>{
      'case': caseName,
      'scratchName': scratchName,
      'payloadBytes': await payload.length(),
    });

    // Fault injection: terminate only the process this parent created.
    child.kill(); // Windows: TerminateProcess; no signal, no enumeration.
    childTerminated = true;
    final exitCode = await child.exitCode.timeout(const Duration(seconds: 10));
    check(
      !childLines.any((line) => line.contains('"event":"child_apply_returned"')),
      'owned child reported a clean apply before termination',
    );
    check(
      (await readJournal())?['finished'] != true,
      'journal was finished before termination: kill point missed',
    );
    emit('owned_child_terminated', <String, Object?>{
      'case': caseName,
      'pid': child.pid,
      'exitCode': exitCode,
      'killPointJournal': killPoint,
      'scratchName': scratchName,
    });

    final projectAtKill = await snapshot(project);
    final journalAtKill = await readJournal();
    await Future.delayed(const Duration(milliseconds: 900));
    final projectAfterWait = await snapshot(project);
    final journalAfterWait = await readJournal();
    check(
      sameSnapshot(projectAtKill, projectAfterWait),
      'automatic replay: project changed after owned child death',
    );
    check(
      jsonEncode(journalAtKill) == jsonEncode(journalAfterWait),
      'journal changed after owned child death',
    );
    emit('no_automatic_replay', <String, Object?>{
      'case': caseName,
      'settleMs': 900,
      'projectEntries': projectAtKill.length,
    });

    final fresh = svc.DeliveryService(storage);
    final interrupted = await fresh.inspectApplication(workId);
    check(
      interrupted.state == svc.DeliveryApplyState.interrupted,
      'expected interrupted, got ${interrupted.state.name}',
    );
    final expectedApplied = caseName == 'after'
        ? <String>['obsolete.txt']
        : <String>[];
    check(
      interrupted.appliedPaths.length == expectedApplied.length &&
          interrupted.appliedPaths.every(expectedApplied.contains),
      'unexpected appliedPaths after interruption: ${interrupted.appliedPaths}',
    );
    check(
      interrupted.conflictPaths.isEmpty,
      'unexpected conflictPaths after interruption: ${interrupted.conflictPaths}',
    );
    emit('inspect_interrupted', <String, Object?>{
      'case': caseName,
      'state': interrupted.state.name,
      'appliedPaths': interrupted.appliedPaths,
      'conflictPaths': interrupted.conflictPaths,
    });

    // Status mapping to `uncertain` is tracked by CoreLead's controller change;
    // this host probe deliberately does not depend on the in-flight bridge API.
    // No UI/native resume is claimed here.

    // Explicit, separate continuation via the real API after user consent,
    // bound to the exact checkpoint observed after the crash.
    final resumed = await fresh.applyDelivery(workId, expected: interrupted);
    check(
      resumed.state == svc.DeliveryApplyState.applied,
      'explicit continuation returned ${resumed.state.name}',
    );
    final finalDigest = sha256.convert(
      await File(p.join(project.path, 'added.txt')).readAsBytes(),
    ).toString();
    final preparedDigest = jsonDecode(childLines.firstWhere(
          (line) => line.contains('"event":"child_prepared"'),
        ))['addedDigest'] as String;
    check(finalDigest == preparedDigest, 'added.txt bytes differ from review');
    check(
      await File(p.join(project.path, 'modified.txt')).readAsString() ==
          modifiedNew,
      'modified.txt not reconciled',
    );
    check(
      await File(p.join(project.path, 'stable.txt')).readAsString() ==
          stableText,
      'unchanged file was altered',
    );
    if (caseName == 'after') {
      check(
        !await File(p.join(project.path, 'obsolete.txt')).exists(),
        'deleted file reappeared after reconciliation',
      );
    }
    final leftovers = <String>[];
    await for (final entity in project.list(followLinks: false)) {
      if (p.basename(entity.path).startsWith('.bot-workspace-')) {
        leftovers.add(p.basename(entity.path));
      }
    }
    check(leftovers.isEmpty, 'scratch not cleaned: $leftovers');
    final finalJournal = (await readJournal())!;
    check(finalJournal['finished'] == true, 'journal not marked finished');
    final reopened = svc.DeliveryService(storage);
    final persisted = await reopened.inspectApplication(workId);
    check(
      persisted.state == svc.DeliveryApplyState.applied,
      'reopened service saw ${persisted.state.name}',
    );
    emit('explicit_reconcile_applied', <String, Object?>{
      'case': caseName,
      'state': resumed.state.name,
      'appliedPaths': resumed.appliedPaths,
      'finalJournal': finalJournal,
      'addedDigest': finalDigest,
      'persistedState': persisted.state.name,
    });

    emit('verdict', <String, Object?>{'case': caseName, 'ok': true});
  } catch (error, stack) {
    emit('verdict', <String, Object?>{
      'case': caseName,
      'ok': false,
      'reason': error.toString(),
      'stack': stack.toString(),
    });
    rethrow;
  } finally {
    final owned = ownedChild;
    if (owned != null && !childTerminated) {
      try {
        owned.kill();
      } catch (_) {
        // The owned child already exited.
      }
    }
    try {
      await root.delete(recursive: true);
    } catch (error) {
      emit('fixture_cleanup_failed', <String, Object?>{
        'case': caseName,
        'reason': error.toString(),
      });
    }
  }
}

Future<void> main(List<String> args) async {
  final child = args.contains('--child');
  final caseIndex = args.indexOf('--case');
  final rootIndex = args.indexOf('--root');
  if (caseIndex == -1 || caseIndex + 1 >= args.length) {
    stderr.writeln('usage: --case after|before [--child --root DIR]');
    exitCode = 2;
    return;
  }
  final caseName = args[caseIndex + 1];
  try {
    if (child) {
      check(rootIndex != -1 && rootIndex + 1 < args.length, 'missing --root');
      await runChild(args[rootIndex + 1], caseName);
    } else {
      await runParent(caseName);
    }
  } catch (error) {
    stderr.writeln('QA failure: $error');
    exitCode = 2;
  }
}
