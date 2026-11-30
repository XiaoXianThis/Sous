import 'dart:async';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

Future<void> _observe(
  WorkspaceController controller,
  bool Function() condition,
) async {
  if (condition()) return;
  final completer = Completer<void>();
  void listener() {
    if (!completer.isCompleted && condition()) completer.complete();
  }

  controller.addListener(listener);
  try {
    await completer.future.timeout(const Duration(seconds: 3));
  } finally {
    controller.removeListener(listener);
  }
}

const OmpRpcException _launcherFailure = OmpRpcException(
  type: 'transport',
  code: 'process_exit',
  delivery: OmpRpcDelivery.definitelyNotSent,
  message: 'OMP exited with code 1 (stderr: 1 line)',
);

Future<
  ({
    Bot supervisor,
    Bot owner,
    Project project,
    WorkItem work,
    ImplementationRequest request,
  })
>
_seedApprovedImplementation({
  required Directory data,
  required Directory source,
}) async {
  final project = Project(
    id: 'project',
    name: 'Ordinary project',
    path: await source.resolveSymbolicLinks(),
  );
  const supervisor = Bot(
    id: 'supervisor',
    name: '主管',
    persona: 'Coordinator',
  );
  final owner = Bot(
    id: 'owner',
    name: 'Project owner',
    persona: 'Director',
    projectId: project.id,
  );
  final work = WorkItem(
    id: 'work',
    title: 'Scoped task',
    originBotId: supervisor.id,
    ownerBotId: owner.id,
    projectId: project.id,
    sourceMessageId: 'question',
    status: WorkStatus.awaitingDecision,
    authorization: WorkAuthorization.readOnly,
  );
  final request = ImplementationRequest(
    id: 'request',
    itemId: work.id,
    botId: supervisor.id,
    scope: 'One approved file',
    sourceMessageId: 'question',
    status: ProposalStatus.pending,
  );
  const question = '请实施：只改 seed.txt';
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  store.put('bot', supervisor.id, supervisor.toJson());
  store.put('bot', owner.id, owner.toJson());
  store.put('project', project.id, project.toJson());
  store.put('item', work.id, work.toJson());
  store.put('implementation', request.id, request.toJson());
  store.put(
    'message',
    'question',
    ChatMessage(
      id: 'question',
      botId: supervisor.id,
      author: MessageAuthor.user,
      text: question,
      createdAt: DateTime.utc(2026, 1, 1),
      status: MessageStatus.delivered,
      itemId: work.id,
    ).toJson(),
    ownerId: supervisor.id,
    searchText: question,
  );
  store.close();
  return (
    supervisor: supervisor,
    owner: owner,
    project: project,
    work: work,
    request: request,
  );
}

Future<void> _persistCopyPath(
  Directory data,
  String workId,
  String copyPath,
) async {
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    final saved = WorkItem.fromJson(store.get('item', workId)!);
    store.put('item', workId, saved.copyWith(copyPath: copyPath).toJson());
  } finally {
    store.close();
  }
}

void main() {
  late Directory temp;
  late Directory data;

  setUp(() async {
    temp = await Directory.systemTemp.createTemp('implementation-copy-retry-');
    data = await Directory(p.join(temp.path, 'data')).create();
  });

  tearDown(() => temp.delete(recursive: true));

  test(
    'a failed implementation launch keeps the private copy and a linked follow-up resumes that exact cwd',
    () async {
      final source = await Directory(p.join(temp.path, 'project')).create();
      final seed = File(p.join(source.path, 'seed.txt'));
      await seed.writeAsString('source original\n');
      final seeded = await _seedApprovedImplementation(
        data: data,
        source: source,
      );

      final launches = <RuntimeRequest>[];
      Future<OmpRuntime> start(RuntimeRequest request) async {
        launches.add(request);
        throw _launcherFailure;
      }

      final host = await WorkspaceController.open(data, startRuntime: start);
      addTearDown(host.close);
      await host.confirmImplementation(seeded.request.id);
      await _observe(
        host,
        () => host.item(seeded.work.id)?.status == WorkStatus.failed,
      );

      expect(launches, hasLength(1));
      final first = launches.single;
      expect(first.readOnly, isFalse);
      expect(first.team, isTrue);
      expect(
        first.sessionKey,
        startsWith('${seeded.owner.id}:${seeded.work.id}:'),
      );
      final savedCopyPath = host.item(seeded.work.id)?.copyPath;
      expect(savedCopyPath, isNotNull);
      final copyPath = savedCopyPath!;
      expect(copyPath, first.workingDirectory);
      expect(
        p.isWithin(await data.resolveSymbolicLinks(), copyPath),
        isTrue,
      );
      expect(host.messages(seeded.supervisor.id).last.text, contains('此消息尚未发送'));
      expect(
        host.messages(seeded.supervisor.id).last.text,
        contains('transport/process_exit'),
      );
      expect(await seed.readAsString(), 'source original\n');
      expect(
        await File(p.join(copyPath, 'seed.txt')).readAsString(),
        'source original\n',
      );

      // Private agent edits stay in the copy; the project directory is intact.
      await File(p.join(copyPath, 'seed.txt')).writeAsString('edited in copy\n');
      await File(p.join(copyPath, 'private.txt')).writeAsString('private edit\n');
      expect(await seed.readAsString(), 'source original\n');
      await host.close();

      final beforeReopen = launches.length;
      final reopened = await WorkspaceController.open(
        data,
        startRuntime: start,
      );
      addTearDown(reopened.close);
      await Future<void>.delayed(Duration.zero);
      // A definite non-delivery is not replayed when the app reopens.
      expect(launches, hasLength(beforeReopen));
      expect(reopened.item(seeded.work.id)?.copyPath, copyPath);
      expect(await seed.readAsString(), 'source original\n');
      expect(
        await File(p.join(copyPath, 'private.txt')).readAsString(),
        'private edit\n',
      );
      expect(
        await File(p.join(copyPath, 'seed.txt')).readAsString(),
        'edited in copy\n',
      );

      // Controller.retry only accepts failed user bubbles, while an
      // autonomous implementation grant has none. The user explicitly quotes
      // the original request in the same private chat (requirement 24), which
      // re-enters the same :write route without a new grant or new copy.
      final followUp = await reopened.send(
        seeded.supervisor.id,
        '继续刚才已授权的实施',
        itemId: seeded.work.id,
        replyToMessageId: 'question',
      );
      await _observe(reopened, () => launches.length > beforeReopen);
      expect(launches, hasLength(beforeReopen + 1));
      final resumed = launches.last;
      expect(resumed.workingDirectory, copyPath);
      expect(resumed.sessionKey, first.sessionKey);
      expect(resumed.readOnly, isFalse);
      expect(resumed.team, isTrue);
      expect(reopened.item(seeded.work.id)?.copyPath, copyPath);
      expect(
        await File(p.join(resumed.workingDirectory, 'private.txt'))
            .readAsString(),
        'private edit\n',
      );
      expect(
        await File(p.join(resumed.workingDirectory, 'seed.txt')).readAsString(),
        'edited in copy\n',
      );
      expect(await seed.readAsString(), 'source original\n');
      await _observe(
        reopened,
        () => reopened
            .messages(seeded.supervisor.id)
            .any((m) => m.id == followUp && m.status == MessageStatus.failed),
      );
      final repeated = reopened.messages(
        seeded.supervisor.id,
      ).firstWhere((m) => m.id == followUp);
      expect(repeated.replyToMessageId, 'question');
      expect(repeated.itemId, seeded.work.id);
    },
  );

  test(
    'a stale recorded copyPath is rejected without starting OMP',
    () async {
      final source = await Directory(p.join(temp.path, 'project')).create();
      final seed = File(p.join(source.path, 'seed.txt'));
      await seed.writeAsString('source original\n');
      final seeded = await _seedApprovedImplementation(
        data: data,
        source: source,
      );

      final launches = <RuntimeRequest>[];
      final host = await WorkspaceController.open(
        data,
        startRuntime: (request) async {
          launches.add(request);
          throw _launcherFailure;
        },
      );
      addTearDown(host.close);
      await host.confirmImplementation(seeded.request.id);
      await _observe(
        host,
        () => host.item(seeded.work.id)?.status == WorkStatus.failed,
      );
      final copyPath = host.item(seeded.work.id)!.copyPath!;
      await File(p.join(copyPath, 'private.txt')).writeAsString('private edit\n');
      await host.close();

      final stale = p.join(data.path, 'missing-workspace', 'workspace');
      await _persistCopyPath(data, seeded.work.id, stale);

      final reopened = await WorkspaceController.open(
        data,
        startRuntime: (request) async {
          launches.add(request);
          throw StateError('A stale copyPath must not start OMP');
        },
      );
      addTearDown(reopened.close);
      expect(launches, hasLength(1));

      final followUp = await reopened.send(
        seeded.supervisor.id,
        '继续刚才已授权的实施',
        itemId: seeded.work.id,
        replyToMessageId: 'question',
      );
      await _observe(
        reopened,
        () => reopened
            .messages(seeded.supervisor.id)
            .any((m) => m.id == followUp && m.status == MessageStatus.failed),
      );
      expect(launches, hasLength(1));
      expect(reopened.item(seeded.work.id)?.copyPath, stale);
      expect(
        await File(p.join(copyPath, 'private.txt')).readAsString(),
        'private edit\n',
      );
      expect(await seed.readAsString(), 'source original\n');
      final failedFollowUp = reopened.messages(
        seeded.supervisor.id,
      ).firstWhere((m) => m.id == followUp);
      expect(failedFollowUp.text, '继续刚才已授权的实施');
      expect(failedFollowUp.detail, contains('未能启动 OMP'));
    },
  );

  test(
    'a copyPath rebound to another work is rejected without starting OMP',
    () async {
      final source = await Directory(p.join(temp.path, 'project')).create();
      final seed = File(p.join(source.path, 'seed.txt'));
      await seed.writeAsString('source original\n');
      final seeded = await _seedApprovedImplementation(
        data: data,
        source: source,
      );

      final launches = <RuntimeRequest>[];
      final host = await WorkspaceController.open(
        data,
        startRuntime: (request) async {
          launches.add(request);
          throw _launcherFailure;
        },
      );
      addTearDown(host.close);
      await host.confirmImplementation(seeded.request.id);
      await _observe(
        host,
        () => host.item(seeded.work.id)?.status == WorkStatus.failed,
      );
      final copyPath = host.item(seeded.work.id)!.copyPath!;
      await File(p.join(copyPath, 'private.txt')).writeAsString('private edit\n');
      await host.close();

      // A different identity's workspace: the recorded path no longer belongs
      // to this item, so it must be rejected instead of adopted and launched.
      final rebound = await Directory(
        p.join(data.path, 'rebound', 'workspace'),
      ).create(recursive: true);
      final sentinel = File(p.join(rebound.path, 'other-work.txt'));
      await sentinel.writeAsString('other identity\n');
      final store = WorkspaceStore.open(
        p.join(data.path, 'workspace.sqlite3'),
      );
      try {
        store.put(
          'item',
          'other',
          WorkItem(
            id: 'other',
            title: 'Another work',
            originBotId: seeded.supervisor.id,
            ownerBotId: seeded.owner.id,
            projectId: seeded.project.id,
            status: WorkStatus.pending,
            authorization: WorkAuthorization.implementation,
            copyPath: rebound.path,
          ).toJson(),
        );
        final saved = WorkItem.fromJson(store.get('item', seeded.work.id)!);
        store.put(
          'item',
          seeded.work.id,
          saved.copyWith(copyPath: rebound.path).toJson(),
        );
      } finally {
        store.close();
      }

      final reopened = await WorkspaceController.open(
        data,
        startRuntime: (request) async {
          launches.add(request);
          throw StateError('A rebound copyPath must not start OMP');
        },
      );
      addTearDown(reopened.close);
      expect(launches, hasLength(1));

      final followUp = await reopened.send(
        seeded.supervisor.id,
        '继续刚才已授权的实施',
        itemId: seeded.work.id,
        replyToMessageId: 'question',
      );
      await _observe(
        reopened,
        () => reopened
            .messages(seeded.supervisor.id)
            .any((m) => m.id == followUp && m.status == MessageStatus.failed),
      );
      expect(launches, hasLength(1));
      expect(reopened.item(seeded.work.id)?.copyPath, rebound.path);
      expect(await sentinel.readAsString(), 'other identity\n');
      expect(
        await File(p.join(copyPath, 'private.txt')).readAsString(),
        'private edit\n',
      );
      expect(await seed.readAsString(), 'source original\n');
    },
  );
}
