import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/delivery/delivery.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

void main() {
  late Directory temp;
  late Directory project;
  late Directory storage;
  late DeliveryService delivery;

  setUp(() async {
    temp = await Directory.systemTemp.createTemp('application-recovery-');
    project = await Directory(p.join(temp.path, 'project')).create();
    storage = Directory(p.join(temp.path, 'private'));
    delivery = DeliveryService(storage);
  });

  tearDown(() async => temp.delete(recursive: true));

  File file(Directory root, String name) => File(p.join(root.path, name));

  Future<File> stage() async {
    await file(project, 'a').writeAsString('old a');
    await file(project, 'b').writeAsString('old b');
    final cwd = await delivery.createWorkspace(
      workId: 'item',
      project: project,
    );
    await file(cwd, 'a').writeAsString('new a');
    await file(cwd, 'b').writeAsString('new b');
    await delivery.prepareDelivery('item');
    return file(cwd.parent, 'application.json');
  }

  Future<void> journal(
    File target,
    int completed, {
    required bool inFlight,
    String? scratchName,
  }) => target.writeAsString(
    jsonEncode({
      'completed': completed,
      'inFlight': inFlight,
      'finished': false,
      if (scratchName != null) 'scratchName': scratchName,
    }),
    flush: true,
  );

  test('reopening after write before acknowledgement is read-only', () async {
    final record = await stage();
    await journal(record, 0, inFlight: true);
    await file(project, 'a').writeAsString('new a');
    await file(project, 'a').setLastModified(DateTime.utc(2001));
    final previousMtime = await file(project, 'a').lastModified();
    final previousJournal = await record.readAsString();

    final reopened = DeliveryService(storage);
    final interrupted = await reopened.inspectApplication('item');
    expect(interrupted.state, DeliveryApplyState.interrupted);
    expect(interrupted.appliedPaths, ['a']);
    expect(interrupted.remainingPaths, ['b']);
    expect(await record.readAsString(), previousJournal);
    expect(await file(project, 'b').readAsString(), 'old b');

    final result = await reopened.applyDelivery('item', expected: interrupted);
    expect(result.state, DeliveryApplyState.applied);
    expect(result.appliedPaths, ['a', 'b']);
    expect(result.remainingPaths, isEmpty);
    expect(await file(project, 'a').lastModified(), previousMtime);
    expect(await file(project, 'b').readAsString(), 'new b');
    expect(
      (await DeliveryService(storage).inspectApplication('item')).state,
      DeliveryApplyState.applied,
    );
  });

  test(
    'confirmation rejects changed progress before mutating remaining files',
    () async {
      final record = await stage();
      await journal(record, 0, inFlight: true);
      final reviewed = await delivery.inspectApplication('item');
      expect(reviewed.remainingPaths, ['a', 'b']);
      await file(project, 'a').writeAsString('new a');
      final journalBefore = await record.readAsString();

      await expectLater(
        delivery.applyDelivery('item', expected: reviewed),
        throwsA(
          isA<DeliveryApplicationChanged>().having(
            (error) => error.current.remainingPaths,
            'remaining paths',
            ['b'],
          ),
        ),
      );
      expect(await file(project, 'b').readAsString(), 'old b');
      expect(await record.readAsString(), journalBefore);
    },
  );

  test('type replacement stays remaining after removal; identical path lists do not hide progress', () async {
    await file(project, 'replace').writeAsString('old file');
    final cwd = await delivery.createWorkspace(
      workId: 'item',
      project: project,
    );
    await file(cwd, 'replace').delete();
    await Directory(p.join(cwd.path, 'replace')).create();
    await delivery.prepareDelivery('item');
    final record = file(cwd.parent, 'application.json');
    await journal(record, 0, inFlight: true);
    final reviewed = await delivery.inspectApplication('item');
    expect(reviewed.state, DeliveryApplyState.interrupted);
    expect(reviewed.remainingPaths, ['replace']);
    expect(reviewed.appliedPaths, isEmpty);

    await file(project, 'replace').delete();
    final current = await delivery.inspectApplication('item');
    expect(current.state, reviewed.state);
    expect(current.remainingPaths, reviewed.remainingPaths);
    expect(current.appliedPaths, reviewed.appliedPaths);
    await expectLater(
      delivery.applyDelivery('item', expected: reviewed),
      throwsA(isA<DeliveryApplicationChanged>()),
    );
    expect(
      await FileSystemEntity.type(p.join(project.path, 'replace')),
      FileSystemEntityType.notFound,
    );

    final continued = await delivery.applyDelivery('item', expected: current);
    expect(continued.state, DeliveryApplyState.applied);
    expect(continued.appliedPaths, ['replace']);
    expect(continued.remainingPaths, isEmpty);
    expect(await Directory(p.join(project.path, 'replace')).exists(), isTrue);
  });

  test(
    'intent without mutation can resume from its original precondition',
    () async {
      final record = await stage();
      const scratchName = '.bot-workspace-0123456789abcdef0123456789abcdef';
      await journal(record, 0, inFlight: true, scratchName: scratchName);
      final scratch = await Directory(p.join(project.path, scratchName))
          .create();
      await file(scratch, 'payload').writeAsString('partial content');
      final interrupted = await delivery.inspectApplication('item');
      expect(interrupted.state, DeliveryApplyState.interrupted);
      expect(interrupted.appliedPaths, isEmpty);
      expect(await file(project, 'a').readAsString(), 'old a');
      expect(await scratch.exists(), isTrue);
      final resumed = await delivery.applyDelivery('item');
      expect(resumed.state, DeliveryApplyState.applied);
      expect(await scratch.exists(), isFalse);
      expect(await file(project, 'a').readAsString(), 'new a');
      expect(await file(project, 'b').readAsString(), 'new b');
    },
  );

  test(
    'resume leaves unexpected scratch contents and project files intact',
    () async {
      final record = await stage();
      const scratchName = '.bot-workspace-fedcba9876543210fedcba9876543210';
      await journal(record, 0, inFlight: true, scratchName: scratchName);
      final scratch = await Directory(p.join(project.path, scratchName))
          .create();
      final payload = await file(
        scratch,
        'payload',
      ).writeAsString('partial content');
      final foreign = await file(
        scratch,
        'unrelated.txt',
      ).writeAsString('user file');

      final result = await delivery.applyDelivery('item');
      expect(result.state, DeliveryApplyState.conflict);
      expect(await file(project, 'a').readAsString(), 'old a');
      expect(await file(project, 'b').readAsString(), 'old b');
      expect(await foreign.readAsString(), 'user file');
      expect(await payload.readAsString(), 'partial content');
    },
  );

  test(
    'editing a completed path blocks continuation of all remaining writes',
    () async {
      final record = await stage();
      await journal(record, 1, inFlight: false);
      await file(project, 'a').writeAsString('user edit');
      final result = await DeliveryService(storage).applyDelivery('item');
      expect(result.state, DeliveryApplyState.conflict);
      expect(result.conflictPaths, ['a']);
      expect(await file(project, 'a').readAsString(), 'user edit');
      expect(await file(project, 'b').readAsString(), 'old b');
      expect((await delivery.readDelivery('item')).changes, hasLength(2));
    },
  );

  test(
    'a coincidental desired value is a conflict without a durable intent',
    () async {
      final record = await stage();
      await file(project, 'a').writeAsString('new a');
      final result = await delivery.applyDelivery('item');
      expect(result.state, DeliveryApplyState.conflict);
      expect(result.conflictPaths, ['a']);
      expect(result.appliedPaths, isEmpty);
      expect(await record.exists(), isFalse);
      expect(await file(project, 'b').readAsString(), 'old b');
    },
  );

  test(
    'a missing project root is a conflict, not a recreated directory',
    () async {
      final record = await stage();
      final moved = await project.rename(p.join(temp.path, 'moved'));
      final result = await delivery.applyDelivery('item');
      expect(result.state, DeliveryApplyState.conflict);
      expect(result.conflictPaths, ['.']);
      expect(await project.exists(), isFalse);
      expect(await record.exists(), isFalse);
      expect(await file(moved, 'a').readAsString(), 'old a');
    },
  );

  test(
    'a malformed private manifest cannot traverse out of the project',
    () async {
      final record = await stage();
      final prepared = Directory(p.join(record.parent.path, 'prepared'));
      final result = file(prepared, 'result.json');
      final outside = await file(
        temp,
        'outside.txt',
      ).writeAsString('user data');
      final target =
          jsonDecode(await result.readAsString()) as Map<String, dynamic>;
      for (final path in [
        '../outside.txt',
        r'..\outside.txt',
        outside.path,
        'a:stream',
      ]) {
        await result.writeAsString(jsonEncode({...target, path: target['a']}));
        await expectLater(
          delivery.applyDelivery('item'),
          throwsA(isA<UnsafeDeliveryPath>()),
        );
        expect(await outside.readAsString(), 'user data');
        expect(await file(project, 'a').readAsString(), 'old a');
        expect(await record.exists(), isFalse);
      }
    },
  );

  test('simultaneous confirmations never overwrite another delivery', () async {
    await stage();
    final other = DeliveryService(storage);
    final cwd = await other.createWorkspace(workId: 'second', project: project);
    await file(cwd, 'a').writeAsString('second delivery');
    await other.prepareDelivery('second');
    final results = await Future.wait([
      delivery.applyDelivery('item'),
      other.applyDelivery('second'),
    ]);
    expect(
      results.map((result) => result.state),
      unorderedEquals([
        DeliveryApplyState.applied,
        DeliveryApplyState.conflict,
      ]),
    );
    final firstWon = results.first.state == DeliveryApplyState.applied;
    expect(
      await file(project, 'a').readAsString(),
      firstWon ? 'new a' : 'second delivery',
    );
    expect(
      await file(project, 'b').readAsString(),
      firstWon ? 'new b' : 'old b',
    );
  });

  test(
    'preflight catches a missing unchanged ancestor before any writes',
    () async {
      final branch = await Directory(p.join(project.path, 'branch')).create();
      await file(project, 'a').writeAsString('old a');
      final cwd = await delivery.createWorkspace(
        workId: 'item',
        project: project,
      );
      await file(cwd, 'a').writeAsString('new a');
      await file(cwd, 'branch/new').writeAsString('new child');
      await delivery.prepareDelivery('item');
      await branch.delete();

      final result = await delivery.applyDelivery('item');
      expect(result.state, DeliveryApplyState.conflict);
      expect(result.conflictPaths, ['branch']);
      expect(await file(project, 'a').readAsString(), 'old a');
      expect(await branch.exists(), isFalse);
    },
  );

  test(
    'file and directory type replacement applies in dependency order',
    () async {
      await file(project, 'will-be-directory').writeAsString('old file');
      await Directory(p.join(project.path, 'will-be-file')).create();
      await file(project, 'will-be-file/child').writeAsString('old child');
      final cwd = await delivery.createWorkspace(
        workId: 'item',
        project: project,
      );
      await file(cwd, 'will-be-directory').delete();
      await Directory(p.join(cwd.path, 'will-be-directory')).create();
      await file(cwd, 'will-be-directory/child').writeAsString('new child');
      await Directory(p.join(cwd.path, 'will-be-file')).delete(recursive: true);
      await file(cwd, 'will-be-file').writeAsString('new file');
      final review = await delivery.prepareDelivery('item');
      expect(
        review.changes
            .where((c) => c.path == 'will-be-file')
            .map((c) => c.kind),
        [DeliveryChangeKind.deleted, DeliveryChangeKind.added],
      );
      expect(
        (await delivery.applyDelivery('item')).state,
        DeliveryApplyState.applied,
      );
      expect(await file(project, 'will-be-file').readAsString(), 'new file');
      expect(
        await file(project, 'will-be-directory/child').readAsString(),
        'new child',
      );
    },
  );
  group('ensureWorkspace retry', () {
    Directory workRoot(Directory copy) => copy.parent;
    File manifest(Directory copy) => file(copy.parent, 'workspace.json');
    Directory baseline(Directory copy) =>
        Directory(p.join(copy.parent.path, 'baseline'));

    Future<Map<String, String>> snapshot(Directory root) async {
      final contents = <String, String>{};
      await for (final entity
          in root.list(recursive: true, followLinks: false)) {
        final relative = p.relative(entity.path, from: root.path);
        contents[relative] =
            entity is File ? await entity.readAsString() : '<directory>';
      }
      return contents;
    }

    Future<void> rejects<T>(
      Future<T> Function() action,
      Object error,
    ) async {
      await expectLater(action(), throwsA(error));
    }

    test('first ensure creates an independent copy and frozen baseline',
        () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );

      expect(await copy.exists(), isTrue);
      expect(await file(copy, 'a').readAsString(), 'old a');
      expect(await baseline(copy).exists(), isTrue);
      expect(await file(baseline(copy), 'a').readAsString(), 'old a');
      expect(await manifest(copy).exists(), isTrue);
      final record = jsonDecode(await manifest(copy).readAsString())
          as Map<String, dynamic>;
      expect(record['workId'], 'item');
      expect(
        await Directory(record['project'] as String).resolveSymbolicLinks(),
        await project.resolveSymbolicLinks(),
      );
      await delivery.prepareDelivery('item');
      expect((await delivery.readDelivery('item')).changes, isEmpty);
    });

    test('second ensure after a failed startup keeps edits and baseline',
        () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      await file(copy, 'work-in-progress').writeAsString('user edit');

      // A new service models the next process start after the failure.
      final restarted = DeliveryService(storage);
      final reopened = await restarted.ensureWorkspace(
        workId: 'item',
        project: project,
        expectedCopyPath: copy.path,
      );

      expect(reopened.path, copy.path);
      expect(await file(reopened, 'a').readAsString(), 'edited a');
      expect(
        await file(reopened, 'work-in-progress').readAsString(),
        'user edit',
      );
      expect(await file(baseline(reopened), 'a').readAsString(), 'old a');
      expect(await file(baseline(reopened), 'work-in-progress').exists(), isFalse);
      expect(await file(project, 'a').readAsString(), 'old a');
      expect(await file(project, 'work-in-progress').exists(), isFalse);
      final record = jsonDecode(await manifest(reopened).readAsString())
          as Map<String, dynamic>;
      expect(record['workId'], 'item');
      expect(
        await Directory(record['project'] as String).resolveSymbolicLinks(),
        await project.resolveSymbolicLinks(),
      );
      expect((await storage.list().toList()).whereType<Directory>(), hasLength(1));

      // Reopening without a remembered path is equally non-destructive.
      final plain = await DeliveryService(storage).ensureWorkspace(
        workId: 'item',
        project: project,
      );
      expect(plain.path, copy.path);
      expect(await file(plain, 'a').readAsString(), 'edited a');
    });

    test('a foreign project origin is refused without touching the copy',
        () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      final foreign = await Directory(p.join(temp.path, 'foreign')).create();
      await file(foreign, 'a').writeAsString('foreign a');
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);
      final beforeForeign = await snapshot(foreign);
      final workDirsBefore = (await storage.list().toList()).length;

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: foreign,
          expectedCopyPath: copy.path,
        ),
        isA<StateError>(),
      );

      expect(await snapshot(work), beforeWork);
      expect(await snapshot(foreign), beforeForeign);
      expect((await storage.list().toList()).length, workDirsBefore);
      expect(await file(project, 'a').readAsString(), 'old a');
    });

    test('an incomplete or malformed manifest is refused and never repaired',
        () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      final work = workRoot(copy);
      for (final corrupt in [
        jsonEncode({'workId': 'item'}),
        jsonEncode({'workId': 'item', 'project': project.path}),
        '{',
      ]) {
        await manifest(copy).writeAsString(corrupt, flush: true);
        final beforeWork = await snapshot(work);
        await rejects(
          () => DeliveryService(storage).ensureWorkspace(
            workId: 'item',
            project: project,
            expectedCopyPath: copy.path,
          ),
          isA<FormatException>(),
        );
        expect(await snapshot(work), beforeWork);
        expect(await manifest(copy).readAsString(), corrupt);
        expect(await file(copy, 'a').readAsString(), 'edited a');
      }
    });

    test('a missing cwd is refused and never recreated', () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await copy.delete(recursive: true);
      expect(await copy.exists(), isFalse);
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: project,
          expectedCopyPath: copy.path,
        ),
        isA<UnsafeDeliveryPath>(),
      );

      expect(await copy.exists(), isFalse);
      expect(await snapshot(work), beforeWork);
      expect(await manifest(copy).exists(), isTrue);
      expect(await file(baseline(copy), 'a').readAsString(), 'old a');
    });

    test('a missing baseline directory is refused and not recreated', () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      await baseline(copy).delete(recursive: true);
      expect(await baseline(copy).exists(), isFalse);
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: project,
          expectedCopyPath: copy.path,
        ),
        isA<UnsafeDeliveryPath>(),
      );

      expect(await baseline(copy).exists(), isFalse);
      expect(await snapshot(work), beforeWork);
      expect(await manifest(copy).exists(), isTrue);
      expect(await file(copy, 'a').readAsString(), 'edited a');
    });

    test('a damaged baseline member is refused and never repaired', () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      await file(baseline(copy), 'a').writeAsString('tampered');
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: project,
          expectedCopyPath: copy.path,
        ),
        isA<FormatException>(),
      );

      expect(await snapshot(work), beforeWork);
      expect(await file(baseline(copy), 'a').readAsString(), 'tampered');
      expect(await file(copy, 'a').readAsString(), 'edited a');
    });

    test('a missing manifest file is refused and never recreated', () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      await manifest(copy).delete();
      expect(await manifest(copy).exists(), isFalse);
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: project,
          expectedCopyPath: copy.path,
        ),
        isA<UnsafeDeliveryPath>(),
      );

      expect(await manifest(copy).exists(), isFalse);
      expect(await snapshot(work), beforeWork);
      expect(await file(copy, 'a').readAsString(), 'edited a');
      expect(await file(baseline(copy), 'a').readAsString(), 'old a');
    });

    test('a different expected copy path is refused without recreating',
        () async {
      await file(project, 'a').writeAsString('old a');
      final copy = await delivery.ensureWorkspace(
        workId: 'item',
        project: project,
      );
      await file(copy, 'a').writeAsString('edited a');
      final decoy = await Directory(p.join(temp.path, 'decoy-copy')).create();
      final work = workRoot(copy);
      final beforeWork = await snapshot(work);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'item',
          project: project,
          expectedCopyPath: decoy.path,
        ),
        isA<StateError>(),
      );

      expect(await snapshot(work), beforeWork);
      expect(await decoy.list().toList(), isEmpty);
      expect(await file(copy, 'a').readAsString(), 'edited a');
    });

    test('an expected copy path never creates a missing workspace', () async {
      final copy = await delivery.ensureWorkspace(
        workId: 'missing-item',
        project: project,
      );
      await copy.parent.delete(recursive: true);
      expect(await copy.parent.exists(), isFalse);

      await rejects(
        () => DeliveryService(storage).ensureWorkspace(
          workId: 'missing-item',
          project: project,
          expectedCopyPath: copy.path,
        ),
        isA<StateError>(),
      );

      expect(await copy.parent.exists(), isFalse);
      expect((await storage.list().toList()).whereType<Directory>(), isEmpty);
    });
  });
}
