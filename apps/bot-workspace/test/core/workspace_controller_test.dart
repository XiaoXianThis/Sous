import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/core/workspace_delivery.dart';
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

void main() {
  late Directory temp;
  late Directory data;

  setUp(() async {
    temp = await Directory.systemTemp.createTemp('workspace-controller-');
    data = await Directory(p.join(temp.path, 'data')).create();
  });
  tearDown(() => temp.delete(recursive: true));

  /// Freezes a two-path delivery in private storage, then simulates a crash
  /// after the first durable write: `a` is applied, `b` is still original.
  /// The SQLite card is stored as [status] (`applying` by default, as mid-call).
  Future<File> stageInterruptedApply({
    required String id,
    required Directory project,
    DeliveryStatus status = DeliveryStatus.applying,
  }) async {
    final a = File(p.join(project.path, 'a'));
    final b = File(p.join(project.path, 'b'));
    await a.writeAsString('old a');
    await b.writeAsString('old b');
    final bridge = WorkspaceDelivery(data);
    final copy = await bridge.createCopy(id, project.path);
    await File(p.join(copy.path, 'a')).writeAsString('new a');
    await File(p.join(copy.path, 'b')).writeAsString('new b');
    final work = WorkItem(
      id: id,
      title: 'Recovery work',
      originBotId: 'supervisor',
      ownerBotId: 'supervisor',
      projectId: 'project',
      status: WorkStatus.running,
      authorization: WorkAuthorization.implementation,
    );
    final delivery = await bridge.stage(
      work,
      summary: 'Recovered result',
      verification: ['Previously recorded verification'],
    );
    final journal = File(p.join(copy.parent.path, 'application.json'));
    await journal.writeAsString(
      jsonEncode({'completed': 1, 'inFlight': false, 'finished': false}),
      flush: true,
    );
    await a.writeAsString('new a');
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    store.put(
      'delivery',
      delivery.id,
      delivery.copyWith(status: status).toJson(),
    );
    store.close();
    return journal;
  }

  test(
    'a launcher failure leaves one reusable identity and original attachments',
    () async {
      var launches = 0;
      final host = await WorkspaceController.open(
        data,
        startRuntime: (_) async {
          launches++;
          throw const OmpRpcException(
            type: 'transport',
            code: 'start_failed',
            delivery: OmpRpcDelivery.definitelyNotSent,
            message: 'Runtime unavailable',
          );
        },
      );
      addTearDown(host.close);
      final bot = host.bots.single;
      final attachment = await host.importAttachmentBytes(
        'sample.png',
        Uint8List.fromList([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
      );
      final original = await host.send(bot.id, 'Original context');
      final id = await host.send(
        bot.id,
        'Find this needle',
        replyToMessageId: original,
        attachments: [attachment],
      );
      await _observe(
        host,
        () => host.messages(bot.id).last.status == MessageStatus.failed,
      );
      expect(host.messages(bot.id).map((message) => message.id), [
        original,
        id,
      ]);
      expect(host.runtimeDisconnected(bot.id), isTrue);
      expect(launches, 2);

      await host.retry(id);
      await _observe(
        host,
        () => host.messages(bot.id).last.status == MessageStatus.failed,
      );
      final matches = host.searchMessages('NEEDLE', botId: bot.id);
      expect(matches.single.id, id);
      expect(matches.single.replyToMessageId, original);
      expect(matches.single.attachments.single.id, attachment.id);
      expect(launches, 3);
      expect(host.items(bot.id), isEmpty);

      await host.close();
      final restored = await WorkspaceController.open(
        data,
        startRuntime: (_) async {
          launches++;
          throw StateError('User retry must not be automatic');
        },
      );
      addTearDown(restored.close);
      expect(restored.messages(bot.id).last.id, id);
      expect(restored.messages(bot.id).last.status, MessageStatus.failed);
      await Future<void>.delayed(Duration.zero);
      expect(launches, 3);
    },
  );

  test('recovery distinguishes an absent send, lost receipt, and interrupted Bot reply', () async {
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    final now = DateTime.now().toUtc();
    for (final (id, state, status) in [
      ('waiting', 'starting', MessageStatus.pending),
      ('unknown', 'sending', MessageStatus.sending),
      ('accepted', 'delivered', MessageStatus.delivered),
      ('accepted-no-reply', 'delivered', MessageStatus.delivered),
    ]) {
      final chat = ChatMessage(
        id: id,
        botId: 'supervisor',
        author: MessageAuthor.user,
        text: id,
        createdAt: now,
        status: status,
      );
      store.put(
        'message',
        id,
        chat.toJson(),
        ownerId: chat.botId,
        searchText: chat.text,
      );
      store.put('input', id, {
        'id': id,
        'kind': 'user',
        'botId': 'supervisor',
        'originBotId': 'supervisor',
        'text': id,
        'sourceMessageId': id,
        'state': state,
      });
    }
    store.put(
      'message',
      'reply',
      ChatMessage(
        id: 'reply',
        botId: 'supervisor',
        author: MessageAuthor.bot,
        text: 'partial',
        status: MessageStatus.streaming,
        createdAt: now,
        replyToMessageId: 'accepted',
      ).toJson(),
      ownerId: 'supervisor',
    );
    store.close();
    var started = false;
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        started = true;
        throw StateError('There is no replay authorization');
      },
    );
    addTearDown(host.close);
    expect(host.messages('supervisor').map((message) => message.status), [
      MessageStatus.failed,
      MessageStatus.uncertain,
      MessageStatus.delivered,
      MessageStatus.delivered,
      MessageStatus.interrupted,
      MessageStatus.complete,
    ]);
    final recovered = host.messages('supervisor');
    expect(
      recovered.firstWhere((message) => message.id == 'reply').text,
      'partial',
    );
    final notice = recovered.last;
    expect(notice.author, MessageAuthor.system);
    expect(notice.replyToMessageId, 'accepted-no-reply');
    expect(notice.text, contains('OMP 已接收'));
    await expectLater(host.retry('accepted-no-reply'), throwsStateError);
    await expectLater(host.retry('unknown'), throwsStateError);
    await host.reconcile('unknown');
    final unresolved = host
        .messages('supervisor')
        .firstWhere((message) => message.id == 'unknown');
    expect(unresolved.status, MessageStatus.uncertain);
    expect(unresolved.detail, contains('不会重复投递'));
    expect(started, isFalse);
    await host.close();
    final reopened = await WorkspaceController.open(
      data,
      startRuntime: (_) async => throw StateError('Do not replay'),
    );
    addTearDown(reopened.close);
    expect(
      reopened
          .messages('supervisor')
          .where((message) => message.author == MessageAuthor.system)
          .single
          .id,
      notice.id,
    );
  });

  test('set-up confirmation grants only the selected directory, then records and revokes a decision', () async {
    final original = Directory(p.join(temp.path, 'suggested'));
    final chosen = await Directory(p.join(temp.path, 'confirmed')).create();
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    final proposal = BotProposal(
      id: 'role',
      botId: 'supervisor',
      name: 'Director',
      persona: 'Project owner',
      projectName: 'Project',
      projectPath: original.path,
      createdAt: DateTime.now().toUtc(),
      status: ProposalStatus.pending,
    );
    store.put('proposal', proposal.id, proposal.toJson());
    store.close();
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        throw StateError(
          'No OMP process is required for an explicit user business decision',
        );
      },
    );
    addTearDown(host.close);
    await expectLater(host.confirmProposal(proposal.id), throwsArgumentError);
    expect(host.bots, hasLength(1));
    expect(host.projects, isEmpty);
    await host.confirmProposal(proposal.id, projectPath: chosen.path);
    final project = host.projects.single;
    expect(project.path, await chosen.resolveSymbolicLinks());
    expect(host.proposals('supervisor').single.projectPath, project.path);
    final director = host.bots.singleWhere(
      (bot) => bot.projectId == project.id,
    );
    final messageId = await host.send(director.id, 'Use a directory, not Git');
    expect(host.decisions(project.id), isEmpty);
    final decisionId = await host.markDecision(project.id, messageId);
    expect(
      host.searchDecisions('not git', projectId: project.id).single.messageId,
      messageId,
    );
    await host.revokeDecision(decisionId);
    expect(host.decisions(project.id).single.revoked, isTrue);
    expect(await original.exists(), isFalse);
    expect(await chosen.list().toList(), isEmpty);
  });

  test('reopen finishes a proven review without replaying OMP or writing the project', () async {
    final project = await Directory(p.join(temp.path, 'ordinary-project'))
        .create();
    final bridge = WorkspaceDelivery(data);
    final workcopy = await bridge.createCopy('review', project.path);
    await File(p.join(workcopy.path, 'result.txt'))
        .writeAsString('review bytes\n');
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    const work = WorkItem(
      id: 'review',
      title: 'Recovery review',
      originBotId: 'supervisor',
      ownerBotId: 'supervisor',
      projectId: 'project',
      status: WorkStatus.running,
      authorization: WorkAuthorization.implementation,
    );
    store.put('item', work.id, work.copyWith(copyPath: workcopy.path).toJson());
    store.put('candidate', work.id, {
      'itemId': work.id,
      'inputId': 'recorded-turn',
      'settled': true,
      'summary': 'Recovery summary',
      'verification': ['Previously recorded terminal observation'],
    });
    store.close();

    var launches = 0;
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        launches++;
        throw StateError('Recovery must not start OMP for a settled review');
      },
    );
    addTearDown(host.close);
    final delivery = host.deliveries(work.id).single;
    expect(delivery.status, DeliveryStatus.pending);
    expect(host.messages(work.originBotId).single.deliveryId, delivery.id);
    final diff = await host.deliveryDiff(delivery.id, 'result.txt');
    expect(diff.before, isNull);
    expect(diff.after, 'review bytes\n'.codeUnits);
    expect(await project.list().toList(), isEmpty);
    expect(launches, 0);

    await host.applyDelivery(delivery.id);
    expect(host.deliveries(work.id).single.status, DeliveryStatus.applied);
    expect(
      await File(p.join(project.path, 'result.txt')).readAsString(),
      'review bytes\n',
    );
  });

  test(
    'implementation confirmation opens a copy for its owner, not the source',
    () async {
      final source = await Directory(p.join(temp.path, 'project')).create();
      final path = await source.resolveSymbolicLinks();
      final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
      final project = Project(
        id: 'project',
        name: 'Ordinary project',
        path: path,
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
        authorization: WorkAuthorization.readOnly,
        status: WorkStatus.awaitingDecision,
      );
      final request = ImplementationRequest(
        id: 'request',
        itemId: work.id,
        botId: supervisor.id,
        scope: 'One approved file',
        sourceMessageId: 'question',
        status: ProposalStatus.pending,
      );
      store.put('bot', supervisor.id, supervisor.toJson());
      store.put('bot', owner.id, owner.toJson());
      store.put('project', project.id, project.toJson());
      store.put('item', work.id, work.toJson());
      store.put('implementation', request.id, request.toJson());
      store.close();

      final started = Completer<RuntimeRequest>();
      final host = await WorkspaceController.open(
        data,
        startRuntime: (request) async {
          started.complete(request);
          throw const OmpRpcException(
            type: 'transport',
            code: 'process_exit',
            delivery: OmpRpcDelivery.definitelyNotSent,
            message: 'OMP exited with code 1 (stderr: 1 line)',
          );
        },
      );
      addTearDown(host.close);
      expect(started.isCompleted, isFalse);
      expect(host.item(work.id)?.copyPath, isNull);
      await host.confirmImplementation(request.id);
      final launch = await started.future.timeout(const Duration(seconds: 3));
      expect(launch.readOnly, isFalse);
      expect(launch.team, isTrue);
      expect(launch.researchTeam, isFalse);
      expect(launch.sessionKey, startsWith('${owner.id}:${work.id}:'));
      expect(launch.tools, [
        'read',
        'edit',
        'write',
        'bash',
        'grep',
        'find',
        'task',
      ]);
      expect(launch.workingDirectory, host.item(work.id)?.copyPath);
      expect(
        p.isWithin(await data.resolveSymbolicLinks(), launch.workingDirectory),
        isTrue,
      );
      expect(await source.list().toList(), isEmpty);
      await _observe(
        host,
        () => host.item(work.id)?.status == WorkStatus.failed,
      );
      expect(host.item(work.id)?.detail, contains('transport/process_exit'));
      expect(host.messages(supervisor.id).last.text, contains('此消息尚未发送'));
      expect(
        host.messages(supervisor.id).last.text,
        contains('OMP exited with code 1'),
      );
    },
  );

  test('structured corrections update only the original owned reply and preserve recorded decisions', () async {
    final project = Project(id: 'project', name: 'Project', path: temp.path);
    final director = Bot(
      id: 'director',
      name: 'Director',
      persona: 'Director',
      projectId: project.id,
    );
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    store.put('bot', director.id, director.toJson());
    store.put('project', project.id, project.toJson());
    final created = DateTime.utc(2026, 1, 1);
    for (final (id, author, authorBotId, itemId) in [
      ('user', MessageAuthor.user, null, null),
      ('reply', MessageAuthor.bot, director.id, null),
      ('other-author', MessageAuthor.bot, 'other', null),
      ('other-item', MessageAuthor.bot, director.id, 'work'),
    ]) {
      final message = ChatMessage(
        id: id,
        botId: director.id,
        author: author,
        authorBotId: authorBotId,
        text: 'Original $id',
        createdAt: created,
        status: MessageStatus.complete,
        itemId: itemId,
        replyToMessageId: id == 'reply' ? 'user' : null,
      );
      store.put(
        'message',
        id,
        message.toJson(),
        ownerId: director.id,
        searchText: message.text,
      );
    }
    store.close();

    final ready = Completer<RuntimeRequest>();
    final release = Completer<void>();
    final host = await WorkspaceController.open(
      data,
      startRuntime: (request) async {
        ready.complete(request);
        await release.future;
        throw StateError('End boundary test before launching the child');
      },
    );
    addTearDown(host.close);
    final oldDecision = await host.markDecision(project.id, 'reply');
    const explicit = 'I explicitly decide that the public feed is read-only.';
    final sourceId = await host.send(
      director.id,
      explicit,
      replyToMessageId: 'reply',
    );
    try {
      final request = await ready.future.timeout(const Duration(seconds: 3));
      var callId = 0;
      Future<Map<String, Object?>> call(
        String name,
        Map<String, Object?> args,
      ) async => request.businessTools
          .singleWhere((tool) => tool.name == name)
          .executeWithId!(args, '${callId++}');
      final before = await call('workspace_list_context', {
        'replyMessageId': 'reply',
      });
      expect(before['reply'], {'messageId': 'reply', 'text': 'Original reply'});
      expect(before['priorReplies'], [
        {'messageId': 'reply', 'preview': 'Original reply'},
      ]);
      for (final forbidden in ['user', 'other-author', 'other-item']) {
        final result = await call('workspace_update_reply', {
          'messageId': forbidden,
          'text': 'Not allowed',
        });
        expect(result['error'], isNotNull);
      }
      final order = host
          .messages(director.id)
          .map((message) => message.id)
          .toList();
      expect(
        await call('workspace_update_reply', {
          'messageId': 'reply',
          'text': 'Corrected answer',
        }),
        {'messageId': 'reply', 'updated': true},
      );
      final found = host
          .searchMessages('Corrected answer', botId: director.id)
          .single;
      expect(
        (found.id, found.createdAt, found.replyToMessageId, found.updated),
        ('reply', created, 'user', true),
      );
      expect(host.messages(director.id).map((message) => message.id), order);
      expect(host.decisions(project.id).single.text, 'Original reply');
      final replacement = await call('workspace_record_decision', {
        'messageId': sourceId,
        'text': 'Public feed is read-only.',
        'evidenceQuote': explicit,
        'replacesId': oldDecision,
      });
      final replacementId = replacement['decisionId'] as String;
      final saved = host.decisions(project.id);
      expect(saved.first.revoked, isTrue);
      expect(
        (saved.last.replacesId, saved.last.messageId),
        (oldDecision, sourceId),
      );
      await host.revokeDecision(replacementId);
      final after = await call('workspace_list_context', {
        'replyMessageId': 'reply',
      });
      expect(after['reply'], {
        'messageId': 'reply',
        'text': 'Corrected answer',
      });
      expect(after['projectDecisions'], isEmpty);
    } finally {
      release.complete();
    }
    await host.close();
    final reopened = await WorkspaceController.open(
      data,
      startRuntime: (_) async => throw StateError('No replay'),
    );
    addTearDown(reopened.close);
    expect(
      reopened
          .searchMessages('Corrected answer', botId: director.id)
          .single
          .updated,
      isTrue,
    );
    expect(
      reopened.decisions(project.id).every((decision) => decision.revoked),
      isTrue,
    );
  });

  test('only the selected received handoff returns a formal result', () async {
    const owner = Bot(id: 'owner', name: 'Director', persona: 'Director');
    const missingResult = '接单 Bot 没有回传处理结果。';
    const work = WorkItem(
      id: 'work',
      title: 'Assessment',
      originBotId: 'supervisor',
      ownerBotId: 'owner',
      sourceMessageId: 'origin',
      status: WorkStatus.uncertain,
      authorization: WorkAuthorization.readOnly,
      detail: missingResult,
    );
    final now = DateTime.utc(2026, 1, 1);
    final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
    store.put('bot', owner.id, owner.toJson());
    const supervisor = Bot(
      id: 'supervisor',
      name: '主管',
      persona: 'Coordinator',
    );
    store.put('bot', supervisor.id, supervisor.toJson());
    store.put('item', work.id, work.toJson());
    for (final (id, recipient, itemId, state) in [
      ('received', owner.id, work.id, HandoffStatus.uncertain),
      ('waiting', owner.id, work.id, HandoffStatus.pending),
      ('different-recipient', 'other', work.id, HandoffStatus.uncertain),
      ('different-item', owner.id, 'other-work', HandoffStatus.uncertain),
    ]) {
      final handoff = Handoff(
        id: id,
        itemId: itemId,
        fromBotId: supervisor.id,
        toBotId: recipient,
        text: 'Read-only assessment',
        createdAt: now,
        status: state,
        detail: id == 'received' ? missingResult : null,
      );
      store.put('handoff', id, handoff.toJson());
      store.put('input', id, {
        'id': id,
        'kind': 'handoff',
        'botId': recipient,
        'originBotId': supervisor.id,
        'itemId': itemId,
        'text': handoff.text,
        'state': state.name,
      });
    }
    store.close();

    final started = Completer<RuntimeRequest>();
    final release = Completer<void>();
    final host = await WorkspaceController.open(
      data,
      startRuntime: (request) async {
        if (!started.isCompleted) started.complete(request);
        await release.future;
        throw StateError('End test at the structured callback boundary');
      },
    );
    addTearDown(host.close);
    try {
      await host.send(
        supervisor.id,
        'Bring back the assessment already done.',
        itemId: work.id,
      );
      final request = await started.future.timeout(const Duration(seconds: 3));
      final report = request.businessTools
          .singleWhere((tool) => tool.name == 'workspace_report_handoff')
          .executeWithId!;
      expect(
        host
            .messages(supervisor.id)
            .where((message) => message.author == MessageAuthor.system),
        isEmpty,
      );
      for (final (target, callId) in [
        (null, 'missing'),
        ('waiting', 'pending'),
        ('different-recipient', 'wrong-recipient'),
        ('different-item', 'wrong-item'),
      ]) {
        final result = await report({
          if (target != null) 'handoffId': target,
          'text': 'not a result',
        }, callId);
        expect(result['error'], isNotNull);
      }
      const evidence = 'Assessment found no existing entries.';
      const target = {'handoffId': 'received', 'text': evidence};
      expect(await report(target, 'first'), {
        'handoffId': 'received',
        'status': 'completed',
      });
      expect(await report(target, 'second'), {
        'handoffId': 'received',
        'status': 'completed',
      });
      final stored = host
          .handoffs(work.id)
          .firstWhere((handoff) => handoff.id == 'received');
      expect(
        (stored.status, stored.text, stored.detail),
        (HandoffStatus.completed, 'Read-only assessment', evidence),
      );
      expect(host.item(work.id)?.detail, 'Read-only assessment');
      final origin = host.searchMessages(evidence, botId: supervisor.id).single;
      expect((origin.itemId, origin.replyToMessageId), (work.id, 'origin'));
      expect(host.searchMessages(evidence, botId: owner.id), isEmpty);
    } finally {
      // Stop scheduling before ending the controlled launcher. An expressly
      // unreceived queued transfer is not part of this scoped test.
      final closing = host.close();
      release.complete();
      await closing;
    }
  });

  test('an interrupted partial apply opens uncertain and needs explicit continuation', () async {
    final project = await Directory(p.join(temp.path, 'project')).create();
    final journal = await stageInterruptedApply(
      id: 'recover',
      project: project,
    );
    final a = File(p.join(project.path, 'a'));
    final b = File(p.join(project.path, 'b'));
    var launches = 0;
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        launches++;
        throw StateError('Recovery must not launch OMP');
      },
    );
    addTearDown(host.close);

    final stored = host.deliveries('recover').single;
    expect(stored.id, 'recover');
    expect(stored.status, DeliveryStatus.uncertain);
    expect(await b.readAsString(), 'old b');
    final journalBefore = await journal.readAsString();
    final appliedMtime = await a.lastModified();

    // The original confirmation only accepts pending deliveries: it cannot
    // resume a partially written application.
    await host.applyDelivery(stored.id);
    expect(host.deliveries('recover').single.status, DeliveryStatus.uncertain);
    expect(await b.readAsString(), 'old b');
    expect(await journal.readAsString(), journalBefore);

    final check = await host.inspectDeliveryApplication(stored.id);
    expect(check.deliveryId, stored.id);
    expect(check.status, DeliveryStatus.uncertain);
    expect(check.appliedPaths, ['a']);
    expect(check.remainingPaths, ['b']);
    expect(check.conflictPaths, isEmpty);
    expect(check.canContinue, isTrue);
    expect(await journal.readAsString(), journalBefore);
    expect(await a.lastModified(), appliedMtime);
    expect(await b.readAsString(), 'old b');

    await host.continueDeliveryApplication(check);
    expect(await a.lastModified(), appliedMtime);
    expect(await b.readAsString(), 'new b');
    expect(host.deliveries('recover').single.status, DeliveryStatus.applied);
    expect(launches, 0);
  });

  test(
    'a stale check cannot re-apply an applied path after it changes',
    () async {
      final project = await Directory(p.join(temp.path, 'project')).create();
      final journal = await stageInterruptedApply(
        id: 'stale',
        project: project,
      );
      final a = File(p.join(project.path, 'a'));
      final b = File(p.join(project.path, 'b'));
      var launches = 0;
      final host = await WorkspaceController.open(
        data,
        startRuntime: (_) async {
          launches++;
          throw StateError('Recovery must not launch OMP');
        },
      );
      addTearDown(host.close);
      final id = host.deliveries('stale').single.id;
      expect(host.deliveries('stale').single.status, DeliveryStatus.uncertain);

      final check = await host.inspectDeliveryApplication(id);
      expect(check.canContinue, isTrue);
      final journalBefore = await journal.readAsString();

      await a.writeAsString('hand edited a');
      try {
        await host.continueDeliveryApplication(check);
      } catch (_) {
        // Stale progress may be rejected by returning or by throwing; the
        // contract under test is that neither the edit nor the remaining path
        // is written again.
      }
      expect(await a.readAsString(), 'hand edited a');
      expect(await b.readAsString(), 'old b');
      expect(await journal.readAsString(), journalBefore);
      final statusAfter = host.deliveries('stale').single.status;
      expect(statusAfter, isNot(DeliveryStatus.applied));
      expect(statusAfter, isNot(DeliveryStatus.applying));
      expect(launches, 0);
    },
  );

  test('a conflicting remaining path blocks continuation and writes', () async {
    final project = await Directory(p.join(temp.path, 'project')).create();
    final journal = await stageInterruptedApply(
      id: 'conflict',
      project: project,
    );
    final a = File(p.join(project.path, 'a'));
    final b = File(p.join(project.path, 'b'));
    await b.writeAsString('hand edited b');
    var launches = 0;
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        launches++;
        throw StateError('Recovery must not launch OMP');
      },
    );
    addTearDown(host.close);
    final id = host.deliveries('conflict').single.id;

    final check = await host.inspectDeliveryApplication(id);
    expect(check.deliveryId, id);
    expect(check.conflictPaths, contains('b'));
    expect(check.canContinue, isFalse);
    final journalBefore = await journal.readAsString();
    try {
      await host.continueDeliveryApplication(check);
    } catch (_) {
      // Explicit continuation of a conflicting check must not write either.
    }
    expect(await a.readAsString(), 'new a');
    expect(await b.readAsString(), 'hand edited b');
    expect(await journal.readAsString(), journalBefore);
    expect(
      host.deliveries('conflict').single.status,
      isNot(DeliveryStatus.applied),
    );
    expect(launches, 0);
  });

  test('a pending card with an interrupted journal is not applied by the original confirmation', () async {
    final project = await Directory(p.join(temp.path, 'project')).create();
    final journal = await stageInterruptedApply(
      id: 'pending',
      project: project,
      status: DeliveryStatus.pending,
    );
    final a = File(p.join(project.path, 'a'));
    final b = File(p.join(project.path, 'b'));
    var launches = 0;
    final host = await WorkspaceController.open(
      data,
      startRuntime: (_) async {
        launches++;
        throw StateError('Recovery must not launch OMP');
      },
    );
    addTearDown(host.close);

    // Startup only reconciles applying/uncertain cards, so this card stays
    // pending even though the private journal already records a partial apply.
    final stored = host.deliveries('pending').single;
    expect(stored.status, DeliveryStatus.pending);
    expect(await b.readAsString(), 'old b');
    final journalBefore = await journal.readAsString();

    await host.applyDelivery(stored.id);
    expect(host.deliveries('pending').single.status, DeliveryStatus.uncertain);
    expect(await a.readAsString(), 'new a');
    expect(await b.readAsString(), 'old b');
    expect(await journal.readAsString(), journalBefore);

    final check = await host.inspectDeliveryApplication(stored.id);
    expect(check.deliveryId, stored.id);
    expect(check.appliedPaths, ['a']);
    expect(check.remainingPaths, ['b']);
    expect(check.canContinue, isTrue);

    await host.continueDeliveryApplication(check);
    expect(await b.readAsString(), 'new b');
    expect(host.deliveries('pending').single.status, DeliveryStatus.applied);
    expect(launches, 0);
  });
}
