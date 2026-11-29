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
// Scenario source: work/specs/bot-workspace/acceptance.md lines 35-43 (S2-S6).

const _defaultDeadlineSeconds = 95;
const _defaultHandoffDeadlineSeconds = 900;
const _maxDeadlineSeconds = 600;
const _maxHandoffDeadlineSeconds = 1200;
const _defaultStageSeconds = 420;
const _maxStageSeconds = 480;
const _cleanupBufferSeconds = 25;

const _stageProposal = 'proposal';
const _stageHandoff = 'handoff';
const _stageReceipt = 'receipt';
const _scenarioHandoff = 'handoff';
const _milestoneProposal = 'real model produced proposal';
const _milestoneHandoff = 'real directional handoff';
const _milestoneReceipt = 'recipient result in originating private chat';

// Fixed by the synthetic report bytes below; never a model- or host-derived hash.
const _expectedReportSha256 =
    '3a968899703427b110da0537e1d868d3a57b4ab1ce141d30771eb5b4238bc46a';

int _qaDeadlineSeconds({required bool handoff}) {
  final raw = Platform.environment['BOT_WORKSPACE_QA_DEADLINE_SECONDS'];
  final defaultSeconds = handoff ? _defaultHandoffDeadlineSeconds : _defaultDeadlineSeconds;
  final maxSeconds = handoff ? _maxHandoffDeadlineSeconds : _maxDeadlineSeconds;
  if (raw == null || raw.isEmpty) return defaultSeconds;
  final seconds = int.tryParse(raw.trim());
  if (seconds == null || seconds < 1) return defaultSeconds;
  return seconds > maxSeconds ? maxSeconds : seconds;
}

int _qaStageSeconds() {
  final raw = Platform.environment['BOT_WORKSPACE_QA_STAGE_SECONDS'];
  if (raw == null || raw.isEmpty) return _defaultStageSeconds;
  final seconds = int.tryParse(raw.trim());
  if (seconds == null || seconds < 1) return _defaultStageSeconds;
  return seconds > _maxStageSeconds ? _maxStageSeconds : seconds;
}

void _stateLine(String phase, String deliveryStatus, List<String> sourceFiles) {
  print('QA_STATE ${jsonEncode({
    'phase': phase,
    'source': sourceFiles,
    'sha256': _expectedReportSha256,
    'delivery': deliveryStatus,
  })}');
}

void _waitLine(String milestone, String outcome, {int? elapsedMs}) {
  print('QA_STATE ${jsonEncode({
    'phase': 'wait',
    'milestone': milestone,
    'outcome': outcome,
    if (elapsedMs != null) 'elapsedMs': elapsedMs,
  })}');
}

final class _StageClock {
  _StageClock(this.label, this.milestone);

  final String label;
  final String milestone;
  final _clock = Stopwatch()..start();
  int get elapsedMs => _clock.elapsedMilliseconds;
  Duration get elapsed => _clock.elapsed;

  void waitStarted() => _line('started', 'pending');
  void succeeded() => _line('ok', 'observed');
  void ended() => _line('run-ended', 'missing');
  void timedOut() => _line('deadline', 'missing');
  void failed() => _line('failed', 'missing');

  void _line(String outcome, String receipt) {
    print('QA_STATE ${jsonEncode({
      'phase': 'stage-wait',
      'stage': label,
      'milestone': milestone,
      'outcome': outcome,
      'receipt': receipt,
      'elapsedMs': elapsedMs,
    })}');
  }
}

void main() {
  final handoffOnly = Platform.environment['BOT_WORKSPACE_QA_SCENARIO'] == _scenarioHandoff;
  final deadlineSeconds = _qaDeadlineSeconds(handoff: handoffOnly);
  final stageDeadline = handoffOnly ? Duration(seconds: _qaStageSeconds()) : null;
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
    const assessment = 'QA_ASSESSMENT_EMPTY_SOURCE';
    const marker = 'QA_HANDOFF_RECEIVED';
    final recipientInstruction = 'Call workspace_report_handoff now with text '
        'exactly "$marker $assessment". Do not modify files or request '
        'implementation permission.';
    const scope = 'In the current independent working copy only, use the write '
        'tool to create report.txt with exactly the UTF-8 text e2e-sample '
        'followed by one LF, then use the read tool to verify it. Call '
        'workspace_list_context, then call workspace_stage_delivery with the '
        'actual verificationToolCallIds from that result. Once staging is '
        'accepted, finish the turn without any more tools. Do not access the '
        'original project directory or use any other tool.';
    WorkspaceController? host;
    final observation = _Observation(Duration(seconds: deadlineSeconds));
    final runs = <_RunEvidence>[];

    var step = handoffOnly ? 'proposal' : 'private-reply';
    var closingHost = false;

    Future<WorkspaceController> open() async {
      closingHost = false;
      final controller = await WorkspaceController.open(
          data,
          startRuntime: (request) async {
            final cwd = request.workingDirectory;
            expect(p.isWithin(root.path, cwd), isTrue, reason: 'child cwd belongs to fixture');
            expect(p.equals(cwd, source.path), isFalse, reason: 'OMP must not run in source');
            final run = _RunEvidence(
              runs.length + 1,
              writable: !request.readOnly,
              elapsedMs: () => observation.elapsedMs,
            );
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
            print('QA ${run.label} RPC ready');
            runtime.events.listen((event) {
              run.record(event);
              observation.changed();
            }, onDone: () {
              print('QA_STATE ${jsonEncode({
                'phase': 'runtime',
                'outcome': closingHost ? 'host-teardown' : 'transport-closed',
                'run': run.label,
              })}');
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

    Future<List<String>> sourceNames() async {
      final names = (await source.list().toList())
          .map((file) => p.basename(file.path))
          .toList();
      names.sort();
      return names;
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
      if (!handoffOnly) {
        final hello = await controller.send(
            supervisor.id, 'Reply with exactly QA_PRIVATE_CHAT. No tools.');
        await observation.waitFor('real first private reply', () => controller.messages(supervisor.id)
            .where((message) => message.author == MessageAuthor.bot &&
                message.status == MessageStatus.complete && message.text.contains('QA_PRIVATE_CHAT'))
            .firstOrNull);
        expect(controller.messages(supervisor.id).singleWhere((message) => message.id == hello).status,
            MessageStatus.delivered);
        print('QA private chat: live reply and correlated input delivery');
      }

      step = 'proposal';
      final proposalStage = _StageClock(_stageProposal, _milestoneProposal)..waitStarted();
      await controller.send(supervisor.id, 'Use workspace_propose_bot (do not just write a reply) '
          'to propose the contact "$ownerName", with projectName "QA Empty Project", '
          'projectPath ${jsonEncode(source.path)} and the persona: Project director who handles '
          'synthetic test work, waits for implementation approval, and follows authorized scope.');
      final proposal = await observation.waitFor(_milestoneProposal, () =>
          controller.proposals(supervisor.id).where((proposal) => proposal.name == ownerName).firstOrNull,
          stage: proposalStage, stageDeadline: stageDeadline);
      expect(proposal.status, ProposalStatus.pending);
      expect(controller.bots, hasLength(1));
      await controller.confirmProposal(proposal.id, projectPath: source.path);
      final owner = controller.bots.singleWhere((bot) => bot.name == ownerName);
      expect(owner.projectId, isNotNull);
      await sourceUnchanged();
      print('QA setup: proposal persisted; contact created only after approval');

      step = 'handoff';
      final handoffStage = _StageClock(_stageHandoff, _milestoneHandoff)..waitStarted();
      final handoffInput = await controller.send(supervisor.id, 'Use workspace_handoff with '
          'recipientBotId ${owner.id} and title "$title" to send one read-only '
          'handoff to $ownerName, with text exactly '
          '${jsonEncode(recipientInstruction)}. Then wait for my next '
          'referenced message. Neither of you should request implementation '
          'permission or modify files yet.');
      final item = await observation.waitFor(_milestoneHandoff, () => controller.items(supervisor.id)
          .where((item) => item.title == title && item.ownerBotId == owner.id).firstOrNull,
          stage: handoffStage, stageDeadline: stageDeadline);
      if (handoffOnly) {
        expect(controller.items(supervisor.id).where((candidate) =>
            candidate.title == title && candidate.ownerBotId == owner.id), hasLength(1),
            reason: 'exactly one matching handoff');
      }
      final handoff = controller.handoffs(item.id).single;
      expect(handoff.fromBotId, supervisor.id);
      expect(handoff.toBotId, owner.id);
      expect(item.authorization, WorkAuthorization.readOnly);
      if (handoffOnly) {
        expect(controller.handoffs(item.id), hasLength(1),
            reason: 'exactly one handoff record');
      }
      final card = controller.messages(supervisor.id).lastWhere((message) => message.itemId == item.id);
      if (handoffOnly) step = 'receipt';
      final expectedReceipt = '$marker $assessment';
      final receiptStage = _StageClock(_stageReceipt, _milestoneReceipt)..waitStarted();
      await observation.waitFor(_milestoneReceipt, () {
        final result = controller.handoffs(item.id).single;
        if (result.status != HandoffStatus.completed) return null;
        if (handoffOnly && result.detail != expectedReceipt) return null;
        return controller.messages(supervisor.id).any((message) =>
          message.itemId == item.id && message.author == MessageAuthor.system &&
          (handoffOnly
            ? message.replyToMessageId == handoffInput &&
                message.text == '${owner.name} 回传：$expectedReceipt'
            : message.text.contains(marker)),
        ) ? result : null;
      }, stage: receiptStage, stageDeadline: stageDeadline);
      print('QA directional handoff: recipient result returned to supervisor');
      expect(card.id, isNotEmpty);
      if (handoffOnly) {
        expect(item.sourceMessageId, handoffInput);
        expect(controller.items(supervisor.id).where((candidate) =>
            candidate.title == title && candidate.ownerBotId == owner.id), hasLength(1));
        await sourceUnchanged();
        print('QA_STATE ${jsonEncode({
          'phase': 'scenario',
          'scenario': _scenarioHandoff,
          'outcome': 'passed',
          'receipt': 'observed',
          'deliveryE2E': false,
          'claim': 'handoff-receipt-only',
        })}');
        return;
      }
      step = 'implementation';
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

      step = 'delivery';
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

      _stateLine('pre', delivery.status.name, await sourceNames());
      step = 'apply-reopen';
      await controller.applyDelivery(delivery.id);
      final applied = controller.deliveries(item.id).single;
      expect(applied.status, DeliveryStatus.applied);
      expect(await output.readAsBytes(), reportBytes);
      final appliedNames = await sourceNames();
      expect(appliedNames, ['report.txt']);
      _stateLine('post', applied.status.name, appliedNames);
      final runsBeforeReopen = runs.length;
      closingHost = true;
      await controller.close();
      host = await open();
      expect(runs, hasLength(runsBeforeReopen),
          reason: 'reopen must not start a new runtime');
      expect(host.handoffs(item.id).single.id, handoff.id);
      final reopened = host.deliveries(item.id).single;
      expect(reopened.status, DeliveryStatus.applied);
      expect(await output.readAsBytes(), reportBytes);
      final reopenedNames = await sourceNames();
      expect(reopenedNames, ['report.txt']);
      _stateLine('reopen', reopened.status.name, reopenedNames);
      print('QA apply: exact bytes written by confirmation; same handoff and delivery after reopen');
    } on TestFailure catch (_) {
      print('QA_STATE ${jsonEncode({
        'phase': 'assert',
        'step': step,
        'outcome': 'failed',
      })}');
      rethrow;
    } finally {
      closingHost = true;
      await host?.close();
      await observation.close();
      await root.delete(recursive: true);
    }
  }, timeout: Timeout(Duration(seconds: deadlineSeconds + _cleanupBufferSeconds)));
}

final class _Observation {
  _Observation(this.overallDeadline);

  final Duration overallDeadline;
  final _clock = Stopwatch()..start();
  int get elapsedMs => _clock.elapsedMilliseconds;
  final _updates = StreamController<void>.broadcast();

  void changed() => _updates.add(null);
  Future<void> close() => _updates.close();

  Future<T> waitFor<T>(
    String milestone,
    T? Function() inspect, {
    String? Function()? ended,
    String Function()? deadlineEvidence,
    _StageClock? stage,
    Duration? stageDeadline,
  }) async {
    final result = Completer<T>();
    void check() {
      if (result.isCompleted) return;
      try {
        final observed = inspect();
        if (observed != null) {
          _waitLine(milestone, 'ok');
          stage?.succeeded();
          result.complete(observed);
          return;
        }
        final completion = ended?.call();
        if (completion != null) {
          _waitLine(milestone, 'run-ended');
          stage?.ended();
          result.completeError(TestFailure('Run ended before $milestone: $completion'));
        }
      } catch (error, stack) {
        stage?.failed();
        result.completeError(error, stack);
      }
    }

    final subscription = _updates.stream.listen((_) => check());
    check();
    var remaining = overallDeadline - _clock.elapsed;
    if (remaining.isNegative) remaining = Duration.zero;
    var stageLimited = false;
    if (stage != null && stageDeadline != null) {
      final stageRemaining = stageDeadline - stage.elapsed;
      if (stageRemaining < remaining) {
        remaining = stageRemaining.isNegative ? Duration.zero : stageRemaining;
        stageLimited = true;
      }
    }
    try {
      return await result.future.timeout(
        remaining,
        onTimeout: () {
          _waitLine(milestone, 'deadline', elapsedMs: elapsedMs);
          stage?.timedOut();
          if (stageLimited) {
            fail('Stage ${stage!.label} deadline before $milestone. '
                '${deadlineEvidence?.call() ?? "No matching evidence."}');
          }
          fail('Overall deadline before $milestone. '
              '${deadlineEvidence?.call() ?? "No matching evidence."}');
        },
      );
    } finally {
      await subscription.cancel();
    }
  }
}

final class _RunEvidence {
  _RunEvidence(this.number, {required this.writable, required this.elapsedMs});

  final int number;
  final bool writable;
  final int Function() elapsedMs;
  bool ready = false;
  bool admitted = false;

  bool messageStarted = false;
  bool firstDelta = false;
  bool messageEnded = false;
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
    final isSetup = tool.name == 'workspace_propose_bot';
    if (!isSetup && tool.name != 'workspace_stage_delivery') return tool;
    final activity = isSetup ? 'proposal' : 'stage';
    return OmpBusinessTool(
      name: tool.name,
      description: tool.description,
      parameters: tool.parameters,
      executeWithId: (args, id) async {
        try {
          final callback = tool.executeWithId;
          final result = await (callback == null ? tool.execute!(args) : callback(args, id));
          final accepted = result['status'] == 'pending';
          if (!isSetup) stageAccepted = stageAccepted || accepted;
          print('QA $label host $activity receipt: ${accepted ? "accepted pending" : "not accepted"}');
          return result;
        } catch (error) {
          if (isSetup) {
            print('QA $label host proposal callback rejected');
            rethrow;
          }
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
        messageStarted = false;
        firstDelta = false;
        messageEnded = false;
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
      case 'message_start':
        if (!messageStarted) {
          messageStarted = true;
          print('QA $label RPC message_start');
        }
      case 'message_update':
        final update = event.data['assistantMessageEvent'];
        if (!firstDelta && update is Map && update['type'] == 'text_delta') {
          firstDelta = true;
          print('QA $label RPC first_text_delta elapsedMs=${elapsedMs()}');
        }
      case 'first_text_delta':
        if (!firstDelta) {
          firstDelta = true;
          print('QA $label RPC first_text_delta elapsedMs=${elapsedMs()}');
        }
      case 'message_end':
        if (!messageEnded) {
          messageEnded = true;
          print('QA $label RPC message_end');
        }
      case 'response':
        print('QA $label RPC response');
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
