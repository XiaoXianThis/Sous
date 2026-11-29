import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// Run explicitly with an authorized OMP executable and model in the environment.
// This exercises the real product host/SQLite/OMP/delivery path, not desktop UI
// or installer acceptance. No model or filesystem results are simulated.
void main() {
  test('real OMP hands off and delivers to an initially empty non-Git project',
      () async {
    final exe = Platform.environment['BOT_WORKSPACE_QA_OMP'];
    final model = Platform.environment['BOT_WORKSPACE_QA_MODEL'];
    if (exe == null || !p.isAbsolute(exe) || !File(exe).existsSync()) {
      fail('Set BOT_WORKSPACE_QA_OMP to the absolute path of the approved OMP executable.');
    }
    if (model == null || model.isEmpty) {
      fail('Set BOT_WORKSPACE_QA_MODEL to the authorized provider/model ID.');
    }
    final root = await Directory.systemTemp.createTemp('bot-workspace-host-qa-');
    final data = Directory(p.join(root.path, 'host'));
    final source = await Directory(p.join(root.path, 'empty')).create();
    final output = File(p.join(source.path, 'report.txt'));
    final reportBytes = utf8.encode('e2e-sample\n');
    const ownerName = 'QA Project Director';
    const title = 'QA Empty Directory Handoff';
    const scope = 'In the current independent working copy only, create report.txt '
        'with exactly the UTF-8 text e2e-sample followed by one LF. Read report.txt '
        'to verify it, call workspace_list_context for verificationToolCallIds, '
        'and call workspace_stage_delivery with those actual verification IDs. '
        'Once staging is accepted, finish the turn without any more tools. '
        'Do not access the original project directory or use any other tool.';
    WorkspaceController? host;
    final observation = _Observation();
    final runs = <_RunEvidence>[];

    Future<WorkspaceController> open() async {
      final controller = await WorkspaceController.open(
          data,
          startRuntime: (request) async {
            final cwd = request.workingDirectory;
            expect(p.isWithin(root.path, cwd), isTrue, reason: 'child cwd belongs to fixture');
            expect(p.equals(cwd, source.path), isFalse, reason: 'OMP must not run in source');
            final run = _RunEvidence(runs.length + 1, writable: !request.readOnly);
            runs.add(run);
            print('QA ${run.label} runtime start requested (resume=${request.sessionId != null})');
            observation.changed();
            final runtime = await OmpRuntime.start(
              executable: exe,
              workingDirectory: cwd,
              sessionDirectory: request.sessionDirectory,
              sessionId: request.sessionId,
              model: model,
              systemPrompt: request.systemPrompt,
              tools: request.tools,
              businessTools: request.businessTools.map(run.observeBusinessTool).toList(),
              team: request.team,
            );
            run.ready = true;
            runtime.events.listen((event) {
              run.record(event);
              observation.changed();
            });
            observation.changed();
            return runtime;
          },
        );
      controller.addListener(observation.changed);
      return controller;
    }
    Future<void> sourceUnchanged() async {
      expect(await source.list().toList(), isEmpty,
          reason: 'no file or .git may appear before confirmation');
    }

    try {
      for (var current = source; current.path != current.parent.path; current = current.parent) {
        expect(await FileSystemEntity.type(p.join(current.path, '.git'), followLinks: false),
            FileSystemEntityType.notFound);
      }
      await sourceUnchanged();
      final controller = host = await open();
      final supervisor = controller.bots.single;
      expect(supervisor.name, '主管');
      final hello = await controller.send(supervisor.id, 'Reply with exactly QA_PRIVATE_CHAT. No tools.');
      await observation.waitFor('real first private reply', () => controller.messages(supervisor.id)
          .where((message) => message.author == MessageAuthor.bot &&
              message.status == MessageStatus.complete && message.text.contains('QA_PRIVATE_CHAT'))
          .firstOrNull);
      expect(controller.messages(supervisor.id).singleWhere((message) => message.id == hello).status,
          MessageStatus.delivered);
      print('QA private chat: live reply and correlated input delivery');

      await controller.send(supervisor.id, 'Use workspace_propose_bot (do not just write a reply) '
          'to propose the contact "$ownerName", with projectName "QA Empty Project", '
          'projectPath ${jsonEncode(source.path)} and the persona: Project director who handles '
          'synthetic test work, waits for implementation approval, and follows authorized scope.');
      final proposal = await observation.waitFor('real model produced proposal', () =>
          controller.proposals(supervisor.id).where((proposal) => proposal.name == ownerName).firstOrNull);
      expect(proposal.status, ProposalStatus.pending);
      expect(controller.bots, hasLength(1));
      await controller.confirmProposal(proposal.id, projectPath: source.path);
      final owner = controller.bots.singleWhere((bot) => bot.name == ownerName);
      expect(owner.projectId, isNotNull);
      await sourceUnchanged();
      print('QA setup: proposal persisted; contact created only after approval');

      await controller.send(supervisor.id, 'Hand off a read-only assessment to '
          '$ownerName as a single new work item titled "$title". Ask the recipient '
          'to send the assessment result back to this private chat with marker '
          'QA_HANDOFF_RECEIVED and wait for my next referenced message. Neither '
          'of you should request implementation permission or modify files yet.');
      final item = await observation.waitFor('real directional handoff', () => controller.items(supervisor.id)
          .where((item) => item.title == title && item.ownerBotId == owner.id).firstOrNull);
      final handoff = controller.handoffs(item.id).single;
      expect(handoff.fromBotId, supervisor.id);
      expect(handoff.toBotId, owner.id);
      expect(item.authorization, WorkAuthorization.readOnly);
      final card = controller.messages(supervisor.id).lastWhere((message) => message.itemId == item.id);
      await observation.waitFor('recipient result in originating private chat', () {
        final result = controller.handoffs(item.id).single;
        return result.status == HandoffStatus.completed && controller.messages(supervisor.id).any(
          (message) => message.itemId == item.id && message.author == MessageAuthor.system &&
              message.text.contains('QA_HANDOFF_RECEIVED'),
        ) ? result : null;
      });
      print('QA directional handoff: recipient result returned to supervisor');
      expect(card.id, isNotEmpty);
      final input = await controller.send(supervisor.id, 'Please use workspace_request_implementation '
          'with the scope below and wait for my approval. Do not implement until I confirm. Scope: $scope',
          replyToMessageId: card.id, itemId: item.id);
      final request = await observation.waitFor('referenced implementation confirmation', () =>
          controller.implementationRequests(supervisor.id).where((request) =>
              request.itemId == item.id && request.status == ProposalStatus.pending).firstOrNull);
      expect(controller.messages(supervisor.id).singleWhere((message) => message.id == input).replyToMessageId,
          card.id);
      expect(controller.item(item.id)!.copyPath, isNull);
      await sourceUnchanged();
      await controller.confirmImplementation(request.id);
      expect(controller.item(item.id)!.authorization, WorkAuthorization.implementation);
      print('QA handoff: origin and scope survived a referenced follow-up');

      String implementationEvidence() {
        final work = controller.item(item.id)!;
        final run = runs.where((run) => run.writable).lastOrNull;
        return '${run?.description ?? "No start of a writable runtime observed"}; '
            'item=${work.status.name}, copyCreated=${work.copyPath != null}';
      }

      final delivery = await observation.waitFor(
        'real OMP write/read and staged delivery',
        () => controller.deliveries(item.id).firstOrNull,
        ended: () {
          final run = runs.where((run) => run.writable).lastOrNull;
          if (run != null && (run.failed || run.settled && !run.stageAccepted)) {
            return implementationEvidence();
          }
          return null;
        },
        deadlineEvidence: implementationEvidence,
      );
      expect(delivery.status, DeliveryStatus.pending);
      expect(delivery.verification, isNotEmpty);
      expect(delivery.changes, hasLength(1));
      expect(delivery.changes.single.path, 'report.txt');
      expect(delivery.changes.single.kind, ChangeKind.added);
      expect(controller.messages(supervisor.id).any((message) => message.deliveryId == delivery.id), isTrue);
      final copy = controller.item(item.id)!.copyPath!;
      expect(p.isWithin(data.path, copy), isTrue);
      expect(await File(p.join(copy, 'report.txt')).readAsBytes(), reportBytes);
      final diff = await controller.deliveryDiff(delivery.id, 'report.txt');
      expect(diff.before, isNull);
      expect(diff.after, reportBytes);
      await sourceUnchanged();
      print('QA review: exact bytes in independent copy and diff, source still empty');

      await controller.applyDelivery(delivery.id);
      expect(controller.deliveries(item.id).single.status, DeliveryStatus.applied);
      expect(await output.readAsBytes(), reportBytes);
      expect((await source.list().toList()).map((file) => p.basename(file.path)), ['report.txt']);
      await controller.close();
      host = await open();
      expect(host.handoffs(item.id).single.id, handoff.id);
      expect(host.deliveries(item.id).single.status, DeliveryStatus.applied);
      expect(await output.readAsBytes(), reportBytes);
      print('QA apply: exact bytes written by confirmation; same handoff and delivery after reopen');
    } finally {
      await host?.close();
      await observation.close();
      await root.delete(recursive: true);
    }
  }, timeout: const Timeout(Duration(seconds: 120)));
}

final class _Observation {
  final _clock = Stopwatch()..start();
  final _updates = StreamController<void>.broadcast();

  void changed() => _updates.add(null);
  Future<void> close() => _updates.close();

  Future<T> waitFor<T>(
    String milestone,
    T? Function() inspect, {
    String? Function()? ended,
    String Function()? deadlineEvidence,
  }) async {
    final result = Completer<T>();
    void check() {
      if (result.isCompleted) return;
      try {
        final observed = inspect();
        if (observed != null) {
          result.complete(observed);
          return;
        }
        final completion = ended?.call();
        if (completion != null) {
          result.completeError(TestFailure('Run ended before $milestone: $completion'));
        }
      } catch (error, stack) {
        result.completeError(error, stack);
      }
    }

    final subscription = _updates.stream.listen((_) => check());
    check();
    try {
      return await result.future.timeout(
        const Duration(seconds: 95) - _clock.elapsed,
        onTimeout: () => fail('Overall deadline before $milestone. '
            '${deadlineEvidence?.call() ?? "No matching evidence."}'),
      );
    } finally {
      await subscription.cancel();
    }
  }
}

final class _RunEvidence {
  _RunEvidence(this.number, {required this.writable});

  final int number;
  final bool writable;
  bool ready = false;
  bool admitted = false;
  bool wrote = false;
  bool verifiedRead = false;
  bool settled = false;
  bool stageRpcSucceeded = false;
  bool stageAccepted = false;
  bool approval = false;
  String? terminal;
  bool get failed => terminal == 'error' || terminal == 'aborted';

  String get label => '#$number ${writable ? "write" : "read"}';
  String get description => '$label readiness=$ready, promptObserved=$admitted, '
      'terminal=${terminal ?? "not observed"}, settled=$settled, '
      'writeSucceeded=$wrote, verifyReadSucceeded=$verifiedRead, '
      'stageRpcSucceeded=$stageRpcSucceeded, stageAccepted=$stageAccepted, '
      'approvalObserved=$approval';

  OmpBusinessTool observeBusinessTool(OmpBusinessTool tool) {
    if (tool.name != 'workspace_stage_delivery') return tool;
    return OmpBusinessTool(
      name: tool.name,
      description: tool.description,
      parameters: tool.parameters,
      executeWithId: (args, id) async {
        try {
          final callback = tool.executeWithId;
          final result = await (callback == null ? tool.execute!(args) : callback(args, id));
          final accepted = result['status'] == 'pending';
          stageAccepted = stageAccepted || accepted;
          print('QA $label host stage receipt: ${accepted ? "accepted pending" : "not accepted"}');
          return result;
        } catch (error) {
          final kind = switch (error) {
            ArgumentError() => 'invalid verification',
            StateError() => 'invalid work state',
            _ => 'unexpected',
          };
          print('QA $label host stage callback rejected: $kind');
          rethrow;
        }
      },
    );
  }

  void record(OmpEvent event) {
    switch (event.type) {
      case 'agent_start':
        admitted = true;
        print('QA $label RPC agent_start');
      case 'host_tool_call':
      case 'tool_execution_end':
        final tool = event.data['toolName'];
        if (tool is String && RegExp(r'^[a-z][a-z0-9_]{0,48}$').hasMatch(tool)) {
          final error = event.data['isError'];
          if (event.type == 'tool_execution_end' && error == false) {
            if (tool == 'write') wrote = true;
            if (tool == 'read') verifiedRead = true;
            if (tool == 'workspace_stage_delivery') stageRpcSucceeded = true;
          }
          final result = error is bool ? ' (isError=$error)' : '';
          print('QA $label RPC ${event.type}: $tool$result');
        }
      case 'prompt_result':
        final status = event.data['status'];
        if (status is String && const {'completed', 'aborted', 'error'}.contains(status)) {
          admitted = true;
          terminal = status;
          settled = event.data['sessionSettled'] == true;
          print('QA $label RPC prompt_result: $status (settled=$settled)');
        }
      case 'session_settled':
        if (terminal != null) settled = true;
      case 'extension_ui_request':
        final method = event.data['method'];
        if (method == 'confirm' || method == 'select') {
          approval = true;
          print('QA $label RPC native approval pending: $method');
        }
    }
  }
}
