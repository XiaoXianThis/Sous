import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/delivery/delivery.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

void main() {
  group('DeliveryService', () {
    late Directory root;
    late Directory project;
    late Directory storage;
    late DeliveryService service;

    setUp(() {
      root = Directory.systemTemp.createTempSync('bot-workspace-delivery-');
      // A real, non-Git directory whose own name contains UTF-8 and a space.
      project = Directory(p.join(root.path, '项目 folder'));
      project.createSync();
      // The private storage does not exist yet: enrollment must create it.
      storage = Directory(p.join(root.path, 'private', 'delivery'));
      service = DeliveryService(storage);
    });

    tearDown(() {
      if (root.existsSync()) root.deleteSync(recursive: true);
    });

    File fileAt(Directory dir, String relative) =>
        File(p.joinAll(<String>[dir.path, ...p.split(relative)]));

    Directory dirAt(Directory dir, String relative) =>
        Directory(p.joinAll(<String>[dir.path, ...p.split(relative)]));

    void writeText(Directory dir, String relative, String text) {
      final file = fileAt(dir, relative);
      file.parent.createSync(recursive: true);
      file.writeAsBytesSync(utf8.encode(text));
    }

    void writeBytes(Directory dir, String relative, List<int> bytes) {
      final file = fileAt(dir, relative);
      file.parent.createSync(recursive: true);
      file.writeAsBytesSync(bytes);
    }

    void writeGitFile(Directory dir, String relative, String target) {
      final file = fileAt(dir, relative);
      file.parent.createSync(recursive: true);
      file.writeAsStringSync('gitdir: $target\n');
    }

    List<int> bytesAt(Directory dir, String relative) =>
        fileAt(dir, relative).readAsBytesSync();

    String textAt(Directory dir, String relative) =>
        utf8.decode(bytesAt(dir, relative));

    bool existsAt(Directory dir, String relative) =>
        FileSystemEntity.typeSync(
          fileAt(dir, relative).path,
          followLinks: false,
        ) !=
        FileSystemEntityType.notFound;

    String relativeTo(Directory dir, FileSystemEntity entity) =>
        p.split(p.relative(entity.path, from: dir.path)).join('/');

    Map<String, List<int>> snapshot(Directory dir) {
      final result = <String, List<int>>{};
      for (final entity in dir.listSync(recursive: true, followLinks: false)) {
        final key = relativeTo(dir, entity);
        if (entity is File) {
          result['file:$key'] = entity.readAsBytesSync();
        } else if (entity is Directory) {
          result['dir:$key'] = const <int>[];
        } else if (entity is Link) {
          result['link:$key'] = utf8.encode(entity.targetSync());
        }
      }
      return result;
    }

    DeliveryChange change(
      DeliveryReview review,
      String path,
      DeliveryChangeKind kind,
    ) {
      return review.changes.singleWhere(
        (item) => item.path == path && item.kind == kind,
        orElse: () => throw StateError(
          'Missing $kind change for "$path"; got ${review.changes.map((c) => '${c.path}:${c.kind}').join(', ')}',
        ),
      );
    }

    Set<String> paths(DeliveryReview review) =>
        review.changes.map((item) => item.path).toSet();

    test(
      'an empty non-Git project enrolls, reviews empty and applies no writes',
      () async {
        const workId = 'empty-project';
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );

        expect(workspace.existsSync(), isTrue);
        expect(workspace.path, isNot(project.path));
        expect(project.listSync(), isEmpty);
        expect((await service.openWorkspace(workId)).path, workspace.path);

        final review = await service.prepareDelivery(workId);
        expect(review.workId, workId);
        expect(review.changes, isEmpty);

        final inspection = await service.inspectApplication(workId);
        expect(inspection.state, DeliveryApplyState.pending);
        expect(inspection.appliedPaths, isEmpty);
        expect(inspection.conflictPaths, isEmpty);

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.appliedPaths, isEmpty);
        expect(applied.conflictPaths, isEmpty);
        expect(project.listSync(), isEmpty);
      },
    );

    test('existing enrollment is never recreated; a fresh service reopens and '
        'reads the frozen review', () async {
      const workId = 'reopen 中文/work';
      final workspace = await service.createWorkspace(
        workId: workId,
        project: project,
      );
      writeText(workspace, 'kept.txt', 'in the copy');
      writeText(project, 'user.txt', 'only in the project');

      await expectLater(
        service.createWorkspace(workId: workId, project: project),
        throwsA(isA<StateError>()),
      );
      expect(textAt(project, 'user.txt'), 'only in the project');

      final reopened = DeliveryService(storage);
      expect((await reopened.openWorkspace(workId)).path, workspace.path);
      expect(
        textAt(await reopened.openWorkspace(workId), 'kept.txt'),
        'in the copy',
      );

      final review = await service.prepareDelivery(workId);
      expect(review.workId, workId);
      final retained = await reopened.readDelivery(workId);
      expect(retained.workId, workId);
      expect(
        retained.changes.map((c) => c.path),
        equals(review.changes.map((c) => c.path)),
      );

      // Freezing happens once: later edits to either tree cannot change it.
      writeText(workspace, 'kept.txt', 'edited after review');
      writeText(workspace, 'late.txt', 'not reviewed');
      writeText(project, 'user.txt', 'edited by user after review');
      final after = await reopened.readDelivery(workId);
      expect(
        after.changes.map((c) => '${c.path}:${c.kind}'),
        equals(retained.changes.map((c) => '${c.path}:${c.kind}')),
      );
      expect(() => after.changes.clear(), throwsUnsupportedError);
    });

    test(
      'adds, modifications, deletes, binary bytes and an emptied subtree',
      () async {
        const workId = 'mixed-changes';
        writeText(project, 'keep.txt', 'keep');
        writeText(project, 'edit.txt', 'before');
        writeText(project, 'remove.txt', 'gone');
        writeText(project, 'tree/old.txt', 'old');
        writeText(project, 'tree/nested/deep.txt', 'deep');
        writeBytes(project, 'binary.dat', <int>[0, 1, 2, 253, 254, 255]);

        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'new.txt', 'added');
        writeText(workspace, 'dir/中文 文件.txt', '内容');
        writeText(workspace, 'edit.txt', 'after');
        writeBytes(workspace, 'binary.dat', <int>[255, 0, 128, 65]);
        fileAt(workspace, 'remove.txt').deleteSync();
        dirAt(workspace, 'tree').deleteSync(recursive: true);

        final review = await service.prepareDelivery(workId);
        expect(review.workId, workId);
        expect(
          paths(review),
          containsAll(<String>[
            'new.txt',
            'dir/中文 文件.txt',
            'edit.txt',
            'binary.dat',
            'remove.txt',
          ]),
        );

        final added = change(review, 'new.txt', DeliveryChangeKind.added);
        expect(added.isDirectory, isFalse);
        expect(added.before, isNull);
        expect(added.after, orderedEquals(utf8.encode('added')));
        expect(
          change(review, 'dir/中文 文件.txt', DeliveryChangeKind.added).after,
          orderedEquals(utf8.encode('内容')),
        );

        final modified = change(
          review,
          'edit.txt',
          DeliveryChangeKind.modified,
        );
        expect(modified.isDirectory, isFalse);
        expect(modified.before, orderedEquals(utf8.encode('before')));
        expect(modified.after, orderedEquals(utf8.encode('after')));
        expect(
          change(review, 'binary.dat', DeliveryChangeKind.modified).after,
          orderedEquals(<int>[255, 0, 128, 65]),
        );

        final deleted = change(
          review,
          'remove.txt',
          DeliveryChangeKind.deleted,
        );
        expect(deleted.isDirectory, isFalse);
        expect(deleted.before, orderedEquals(utf8.encode('gone')));
        expect(deleted.after, isNull);

        final pruned = review.changes.where((c) => c.path.startsWith('tree/'));
        expect(pruned, isNotEmpty);
        expect(
          pruned.every((c) => c.kind == DeliveryChangeKind.deleted),
          isTrue,
        );

        final inspection = await service.inspectApplication(workId);
        expect(inspection.state, DeliveryApplyState.pending);
        expect(inspection.appliedPaths, isEmpty);
        expect(textAt(project, 'edit.txt'), 'before');
        expect(existsAt(project, 'new.txt'), isFalse);

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.conflictPaths, isEmpty);
        expect(applied.appliedPaths.toSet(), equals(paths(review)));

        expect(textAt(project, 'keep.txt'), 'keep');
        expect(textAt(project, 'new.txt'), 'added');
        expect(textAt(project, 'dir/中文 文件.txt'), '内容');
        expect(textAt(project, 'edit.txt'), 'after');
        expect(
          bytesAt(project, 'binary.dat'),
          orderedEquals(<int>[255, 0, 128, 65]),
        );
        expect(existsAt(project, 'remove.txt'), isFalse);
        expect(dirAt(project, 'tree').existsSync(), isFalse);
        // The working copy remains a separate, intact tree.
        expect(textAt(workspace, 'edit.txt'), 'after');
      },
    );

    test(
      'inspection is read-only and repeated application is idempotent',
      () async {
        const workId = 'repeat-apply';
        writeText(project, 'a.txt', 'base');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'a.txt', 'from delivery');
        writeText(workspace, 'b.txt', 'another file');
        final review = await service.prepareDelivery(workId);
        expect(review.changes, hasLength(2));

        final first = await service.applyDelivery(workId);
        expect(first.state, DeliveryApplyState.applied);
        final settled = snapshot(project);

        final inspected = await service.inspectApplication(workId);
        expect(inspected.state, DeliveryApplyState.applied);
        expect(snapshot(project), equals(settled));

        final repeated = await service.applyDelivery(workId);
        expect(repeated.state, DeliveryApplyState.applied);
        expect(repeated.conflictPaths, isEmpty);
        expect(snapshot(project), equals(settled));
        expect(() => repeated.appliedPaths.clear(), throwsUnsupportedError);

        // A later copy edit cannot change the already frozen review or reapply.
        writeText(workspace, 'c.txt', 'too late');
        expect(
          (await service.prepareDelivery(workId)).changes.map((c) => c.path),
          equals(review.changes.map((c) => c.path)),
        );
        expect(
          (await service.applyDelivery(workId)).state,
          DeliveryApplyState.applied,
        );
        expect(existsAt(project, 'c.txt'), isFalse);
        expect(snapshot(project), equals(settled));
      },
    );

    test(
      'an initial conflict performs zero writes and keeps both sides',
      () async {
        const workId = 'initial-conflict';
        writeText(project, 'shared.txt', 'base');
        writeText(project, 'stable.txt', 'stable');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'shared.txt', 'from delivery');
        writeText(workspace, 'new.txt', 'from delivery');
        final review = await service.prepareDelivery(workId);
        expect(paths(review), containsAll(<String>['shared.txt', 'new.txt']));

        writeText(project, 'shared.txt', 'user edit');
        writeText(project, 'user.txt', 'user only');
        final before = snapshot(project);

        final inspection = await service.inspectApplication(workId);
        expect(inspection.state, DeliveryApplyState.conflict);
        expect(inspection.conflictPaths, contains('shared.txt'));
        expect(snapshot(project), equals(before));

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.conflict);
        expect(applied.conflictPaths, contains('shared.txt'));
        expect(applied.appliedPaths, isEmpty);
        expect(snapshot(project), equals(before));
        expect(textAt(workspace, 'shared.txt'), 'from delivery');
        expect(textAt(workspace, 'new.txt'), 'from delivery');
      },
    );

    test(
      'unrelated user additions are preserved during a clean apply',
      () async {
        const workId = 'unrelated-additions';
        writeText(project, 'base.txt', 'base');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'added/中文 file.txt', 'delivered');
        await service.prepareDelivery(workId);

        writeText(project, 'unrelated 中文.txt', 'user');
        writeText(project, 'nested/unrelated.txt', 'also user');

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.conflictPaths, isEmpty);
        expect(textAt(project, 'unrelated 中文.txt'), 'user');
        expect(textAt(project, 'nested/unrelated.txt'), 'also user');
        expect(textAt(project, 'added/中文 file.txt'), 'delivered');
      },
    );

    test(
      'a user-created descendant inside a removed directory conflicts',
      () async {
        const workId = 'removed-directory-descendant';
        writeText(project, 'tree/old.txt', 'old');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        dirAt(workspace, 'tree').deleteSync(recursive: true);
        final review = await service.prepareDelivery(workId);
        expect(paths(review), contains('tree/old.txt'));

        writeText(project, 'tree/新增 file.txt', 'user addition');
        final before = snapshot(project);

        final inspection = await service.inspectApplication(workId);
        expect(inspection.state, DeliveryApplyState.conflict);
        expect(
          inspection.conflictPaths.any((path) => path.startsWith('tree/')),
          isTrue,
        );
        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.conflict);
        expect(applied.appliedPaths, isEmpty);
        expect(snapshot(project), equals(before));
        expect(textAt(project, 'tree/old.txt'), 'old');
        expect(textAt(project, 'tree/新增 file.txt'), 'user addition');
      },
    );

    test(
      'same-path add/delete collisions conflict without any writes',
      () async {
        const workId = 'same-path-collision';
        writeText(project, 'gone.txt', 'baseline');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        fileAt(workspace, 'gone.txt').deleteSync();
        writeText(workspace, 'fresh.txt', 'from delivery');
        final review = await service.prepareDelivery(workId);
        expect(paths(review), containsAll(<String>['gone.txt', 'fresh.txt']));

        // The user recreates a deleted path and independently creates an added one.
        writeText(project, 'gone.txt', 'user recreation');
        writeText(project, 'fresh.txt', 'user version');
        final before = snapshot(project);

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.conflict);
        expect(
          applied.conflictPaths,
          containsAll(<String>['gone.txt', 'fresh.txt']),
        );
        expect(applied.appliedPaths, isEmpty);
        expect(snapshot(project), equals(before));
      },
    );

    test(
      'file/directory replacement emits delete and add entries and applies',
      () async {
        const workId = 'type-replacement';
        writeText(project, 'swap', 'a file');
        writeText(project, 'swap2/child.txt', 'a child');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );

        fileAt(workspace, 'swap').deleteSync();
        writeText(workspace, 'swap/inner.txt', 'now a directory');
        dirAt(workspace, 'swap2').deleteSync(recursive: true);
        writeText(workspace, 'swap2', 'now a file');

        final review = await service.prepareDelivery(workId);
        final fileToDirDelete = change(
          review,
          'swap',
          DeliveryChangeKind.deleted,
        );
        final fileToDirAdd = change(review, 'swap', DeliveryChangeKind.added);
        expect(fileToDirDelete.isDirectory, isFalse);
        expect(fileToDirDelete.before, orderedEquals(utf8.encode('a file')));
        expect(fileToDirDelete.after, isNull);
        expect(fileToDirAdd.isDirectory, isTrue);
        expect(fileToDirAdd.before, isNull);
        expect(fileToDirAdd.after, isNull);
        expect(
          change(review, 'swap/inner.txt', DeliveryChangeKind.added).after,
          orderedEquals(utf8.encode('now a directory')),
        );

        final dirToFileDelete = change(
          review,
          'swap2',
          DeliveryChangeKind.deleted,
        );
        final dirToFileAdd = change(review, 'swap2', DeliveryChangeKind.added);
        expect(dirToFileDelete.isDirectory, isTrue);
        expect(dirToFileDelete.before, isNull);
        expect(dirToFileAdd.isDirectory, isFalse);
        expect(dirToFileAdd.before, isNull);
        expect(dirToFileAdd.after, orderedEquals(utf8.encode('now a file')));
        expect(
          review.changes
              .where((c) => c.path == 'swap2' || c.path == 'swap2/child.txt')
              .map((c) => c.kind),
          containsAll(<DeliveryChangeKind>[
            DeliveryChangeKind.deleted,
            DeliveryChangeKind.added,
            DeliveryChangeKind.deleted,
          ]),
        );

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.conflictPaths, isEmpty);
        expect(dirAt(project, 'swap').existsSync(), isTrue);
        expect(textAt(project, 'swap/inner.txt'), 'now a directory');
        expect(fileAt(project, 'swap2').existsSync(), isTrue);
        expect(textAt(project, 'swap2'), 'now a file');
      },
    );

    test(
      'private storage cannot be nested in the project or alias it',
      () async {
        const workId = 'nested-storage';
        final before = snapshot(project);
        final nested = Directory(p.join(project.path, 'private', 'delivery'));
        final nestedService = DeliveryService(nested);
        await expectLater(
          nestedService.createWorkspace(workId: workId, project: project),
          throwsArgumentError,
        );
        expect(nested.existsSync(), isFalse);
        expect(snapshot(project), equals(before));

        await expectLater(
          DeliveryService(project)
              .createWorkspace(workId: workId, project: project),
          throwsArgumentError,
        );
        await expectLater(
          DeliveryService(root)
              .createWorkspace(workId: workId, project: project),
          throwsArgumentError,
        );
        expect(snapshot(project), equals(before));
        expect(
          root.listSync().map((e) => p.basename(e.path)),
          equals(<String>['项目 folder']),
        );
      },
    );

    test(
      'malicious work IDs stay hashed inside storage and never escape',
      () async {
        final ids = <String>[
          '../escape',
          '..\\escape',
          'a/../../escape',
          '/absolute/escape',
          'C:\\Windows\\Temp\\escape',
          '项目 id/with spaces',
          '.',
          '..',
          'a/../b',
          'b',
          'x/./y',
        ];
        final prefix = p.normalize(storage.path).replaceAll('\\', '/');
        for (final workId in ids) {
          final workspace = await service.createWorkspace(
            workId: workId,
            project: project,
          );
          final normalized = p.normalize(workspace.path).replaceAll('\\', '/');
          expect(
            normalized.startsWith('$prefix/'),
            isTrue,
            reason: 'workId "$workId" escaped storage: ${workspace.path}',
          );
          expect(existsAt(root, 'escape'), isFalse);
          expect(existsAt(root, 'absolute'), isFalse);
          expect(Directory(p.join(root.path, 'Windows')).existsSync(), isFalse);
          expect((await service.openWorkspace(workId)).path, workspace.path);
        }

        // Distinct IDs hash to distinct workspaces even when paths normalize alike.
        final one = await service.openWorkspace('a/../b');
        final two = await service.openWorkspace('b');
        expect(one.path, isNot(two.path));

        writeText(project, 'shared.txt', 'base');
        final hashedWork = await service.createWorkspace(
          workId: '../escape-review',
          project: project,
        );
        writeText(hashedWork, 'shared.txt', 'delivered');
        final review = await service.prepareDelivery('../escape-review');
        expect(review.workId, '../escape-review');
        expect(paths(review), contains('shared.txt'));
        expect(
          (await service.inspectApplication('../escape-review')).state,
          DeliveryApplyState.pending,
        );
        expect(textAt(project, 'shared.txt'), 'base');
        final applied = await service.applyDelivery('../escape-review');
        expect(applied.state, DeliveryApplyState.applied);
        expect(textAt(project, 'shared.txt'), 'delivered');
        expect(existsAt(root, 'escape'), isFalse);

        await expectLater(
          service.createWorkspace(workId: '', project: project),
          throwsArgumentError,
        );
        await expectLater(service.openWorkspace(''), throwsArgumentError);
      },
    );

    test('UTF-8 Chinese and spaced relative paths apply exactly', () async {
      const workId = 'utf8-relative-paths';
      writeText(project, '资料/旧 文件.txt', '旧内容');
      writeText(project, '空间 目录/待删 文件.txt', '删除');
      final workspace = await service.createWorkspace(
        workId: workId,
        project: project,
      );
      writeText(workspace, '资料/新 文件.txt', '新内容 内容');
      writeText(workspace, '资料/旧 文件.txt', '已修改');
      fileAt(workspace, '空间 目录/待删 文件.txt').deleteSync();

      final review = await service.prepareDelivery(workId);
      expect(
        paths(review),
        containsAll(<String>['资料/新 文件.txt', '资料/旧 文件.txt', '空间 目录/待删 文件.txt']),
      );
      final applied = await service.applyDelivery(workId);
      expect(applied.state, DeliveryApplyState.applied);
      expect(applied.conflictPaths, isEmpty);
      expect(textAt(project, '资料/新 文件.txt'), '新内容 内容');
      expect(textAt(project, '资料/旧 文件.txt'), '已修改');
      expect(existsAt(project, '空间 目录/待删 文件.txt'), isFalse);
    });

    test(
      'symlinks in the project and in the copy are refused, never followed',
      () async {
        final outside = Directory(p.join(root.path, 'outside'));
        outside.createSync();
        writeText(outside, 'secret.txt', 'outside');

        final linkedProject = Directory(p.join(root.path, 'linked project'));
        linkedProject.createSync();
        writeText(linkedProject, 'plain.txt', 'plain');
        Link(p.join(linkedProject.path, 'leaf.txt'))
            .createSync(fileAt(outside, 'secret.txt').path);
        Link(p.join(linkedProject.path, 'parent')).createSync(outside.path);

        await expectLater(
          service.createWorkspace(
            workId: 'project-links',
            project: linkedProject,
          ),
          throwsA(isA<UnsafeDeliveryPath>()),
        );
        expect(textAt(outside, 'secret.txt'), 'outside');

        final workspace = await service.createWorkspace(
          workId: 'copy-links',
          project: project,
        );
        writeText(workspace, 'plain.txt', 'plain');
        Link(p.join(workspace.path, 'escape')).createSync(outside.path);
        await expectLater(
          service.prepareDelivery('copy-links'),
          throwsA(isA<UnsafeDeliveryPath>()),
        );
        expect(textAt(outside, 'secret.txt'), 'outside');
        expect(existsAt(outside, 'plain.txt'), isFalse);
      },
      skip: _symlinkProbe
          ? false
          : 'Link.create is unavailable (needs privilege on Windows)',
    );

    test(
      'links introduced after staging conflict instead of writing through',
      () async {
        const workId = 'late-link';
        final outside = Directory(p.join(root.path, 'late outside'));
        outside.createSync();
        writeText(outside, 'secret.txt', 'outside');
        writeText(project, 'leaf.txt', 'base');
        writeText(project, 'parent/child.txt', 'base');
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'leaf.txt', 'delivered');
        writeText(workspace, 'parent/child.txt', 'delivered');
        await service.prepareDelivery(workId);

        fileAt(project, 'leaf.txt').deleteSync();
        Link(fileAt(project, 'leaf.txt').path)
            .createSync(fileAt(outside, 'secret.txt').path);
        dirAt(project, 'parent').deleteSync(recursive: true);
        Link(p.join(project.path, 'parent')).createSync(outside.path);

        final inspection = await service.inspectApplication(workId);
        expect(inspection.state, DeliveryApplyState.conflict);
        expect(inspection.conflictPaths, contains('leaf.txt'));
        expect(
          inspection.conflictPaths.any(
            (path) => path == 'parent' || path.startsWith('parent/'),
          ),
          isTrue,
        );

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.conflict);
        expect(applied.appliedPaths, isEmpty);
        expect(
          Link(fileAt(project, 'leaf.txt').path).targetSync(),
          fileAt(outside, 'secret.txt').path,
        );
        expect(Link(p.join(project.path, 'parent')).targetSync(), outside.path);
        expect(textAt(outside, 'secret.txt'), 'outside');
      },
      skip: _symlinkProbe
          ? false
          : 'Link.create is unavailable (needs privilege on Windows)',
    );

    test(
      'Windows junctions are refused like symlinks when creatable',
      () async {
        final outside = Directory(p.join(root.path, 'junction outside'));
        outside.createSync();
        writeText(outside, 'secret.txt', 'outside');

        final linkedProject = Directory(p.join(root.path, 'junction project'));
        linkedProject.createSync();
        writeText(linkedProject, 'plain.txt', 'plain');
        _createJunction(p.join(linkedProject.path, 'parent'), outside.path);

        await expectLater(
          service.createWorkspace(
            workId: 'project-junction',
            project: linkedProject,
          ),
          throwsA(isA<UnsafeDeliveryPath>()),
        );
        expect(textAt(outside, 'secret.txt'), 'outside');
      },
      skip: _junctionProbe ? false : 'Windows junction creation is unavailable',
    );

    test(
      '.git gitfiles in the source are neither copied nor written back',
      () async {
        const workId = 'source-gitfile';
        final outside = Directory(p.join(root.path, 'unrelated gitdir'));
        outside.createSync();
        writeText(outside, 'config', 'outside config');
        final gitfile = 'gitdir: ${outside.path}\n';
        writeGitFile(project, '.git', outside.path);
        writeGitFile(project, 'nested/.Git', outside.path);
        Directory(p.join(project.path, 'dir', '.git'))
            .createSync(recursive: true);
        writeText(project, 'dir/.git/config', 'local config');
        writeText(project, 'tracked.txt', 'base');

        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        expect(existsAt(workspace, '.git'), isFalse);
        expect(existsAt(workspace, 'nested/.Git'), isFalse);
        expect(existsAt(workspace, 'dir/.git'), isFalse);
        expect(textAt(workspace, 'tracked.txt'), 'base');
        expect(fileAt(project, '.git').readAsStringSync(), gitfile);
        expect(fileAt(project, 'nested/.Git').readAsStringSync(), gitfile);
        expect(textAt(outside, 'config'), 'outside config');

        writeText(workspace, 'tracked.txt', 'delivered');
        final review = await service.prepareDelivery(workId);
        expect(paths(review), contains('tracked.txt'));
        expect(
          review.changes.every(
            (change) => !change.path
                .split('/')
                .any((part) => part.toLowerCase() == '.git'),
          ),
          isTrue,
        );

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.conflictPaths, isEmpty);
        expect(textAt(project, 'tracked.txt'), 'delivered');
        expect(fileAt(project, '.git').readAsStringSync(), gitfile);
        expect(fileAt(project, 'nested/.Git').readAsStringSync(), gitfile);
        expect(textAt(project, 'dir/.git/config'), 'local config');
        expect(textAt(outside, 'config'), 'outside config');
      },
    );

    test(
      '.git metadata created in the copy is no change and never writes back',
      () async {
        const workId = 'copy-gitfile';
        final outside = Directory(p.join(root.path, 'copy gitdir'));
        outside.createSync();
        writeText(outside, 'config', 'outside config');
        writeText(project, 'normal.txt', 'base');
        Directory(p.join(project.path, 'nested')).createSync();
        Directory(p.join(project.path, 'deep')).createSync();
        final workspace = await service.createWorkspace(
          workId: workId,
          project: project,
        );
        writeText(workspace, 'normal.txt', 'delivered');
        writeGitFile(workspace, '.git', outside.path);
        writeGitFile(workspace, 'nested/.GIT', outside.path);
        Directory(p.join(workspace.path, 'deep', '.git'))
            .createSync(recursive: true);
        writeText(workspace, 'deep/.git/config', 'copy metadata');

        final review = await service.prepareDelivery(workId);
        expect(paths(review), equals(<String>{'normal.txt'}));
        final before = snapshot(project);

        final applied = await service.applyDelivery(workId);
        expect(applied.state, DeliveryApplyState.applied);
        expect(applied.conflictPaths, isEmpty);
        expect(
          applied.appliedPaths.every(
            (path) =>
                !path.split('/').any((part) => part.toLowerCase() == '.git'),
          ),
          isTrue,
        );
        final expected = Map<String, List<int>>.from(before);
        expected['file:normal.txt'] = utf8.encode('delivered');
        expect(snapshot(project), equals(expected));
        expect(existsAt(project, '.git'), isFalse);
        expect(existsAt(project, 'nested/.GIT'), isFalse);
        expect(existsAt(project, 'deep/.git'), isFalse);
        expect(textAt(outside, 'config'), 'outside config');
      },
    );
  });
}

bool _symlinksAvailable() {
  final probe = Directory.systemTemp.createTempSync('bw-symlink-probe-');
  try {
    final target = Directory(p.join(probe.path, 'target'))..createSync();
    final link = Link(p.join(probe.path, 'link'));
    link.createSync(target.path);
    return FileSystemEntity.typeSync(link.path, followLinks: false) ==
        FileSystemEntityType.link;
  } catch (_) {
    return false;
  } finally {
    probe.deleteSync(recursive: true);
  }
}

bool _junctionsAvailable() {
  if (!Platform.isWindows) return false;
  final probe = Directory.systemTemp.createTempSync('bw-junction-probe-');
  try {
    final target = Directory(p.join(probe.path, 'target'))..createSync();
    final link = p.join(probe.path, 'junction');
    final result = Process.runSync('cmd', <String>[
      '/c',
      'mklink',
      '/J',
      link,
      target.path,
    ]);
    return result.exitCode == 0 && Directory(link).existsSync();
  } catch (_) {
    return false;
  } finally {
    probe.deleteSync(recursive: true);
  }
}

void _createJunction(String link, String target) {
  final result = Process.runSync('cmd', <String>[
    '/c',
    'mklink',
    '/J',
    link,
    target,
  ]);
  if (result.exitCode != 0) {
    fail('mklink /J failed for "$link" -> "$target": ${result.stderr}');
  }
}

final bool _symlinkProbe = _symlinksAvailable();
final bool _junctionProbe = _junctionsAvailable();
