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
}
