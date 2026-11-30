import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:bot_workspace/core/workspace_controller.dart';
import 'package:bot_workspace/runtime/omp_runtime.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:path/path.dart' as p;

// Focused, host-side 0E proof (断线 / 重发 / 恢复), Windows real-model track.
//
// Run from apps/bot-workspace/ with the same absolute-OMP / model env as the
// other live QA tools:
//   BOT_WORKSPACE_QA_OMP=<absolute path to approved omp.exe>
//   BOT_WORKSPACE_QA_MODEL=<provider/model>
//   flutter test --no-pub tool/qa/windows_chat_recovery_test.dart
//
// Hard scope:
//  - real OMP process + real model via the device's existing auth entry;
//  - the ONLY injected fault is a controlled failure before the first OMP
//    process is created (startup fault injection), never a fake reply, fake
//    OMP frame or fabricated terminal;
//  - explicit same-message retry through WorkspaceController.retry();
//  - a genuine OmpRuntime.close() after the first real text delta, then a
//    real controller reopen to prove the same bubble is not auto-replayed;
//  - synthetic markers and a fresh OS temp directory per run; no GUI, no
//    installer, no credential read/export, no full-suite run.
//
// Scenario source: work/specs/bot-workspace/tasks.md 0E (line 24) and
// acceptance.md 0E row (line 15) + lifecycle row (line 65).

const _defaultDeadlineSeconds = 300;
const _maxDeadlineSeconds = 900;
const _reopenQuietSeconds = 8;
const _cleanupBufferSeconds = 25;

int _deadlineSeconds() {
  final raw = Platform.environment['BOT_WORKSPACE_QA_DEADLINE_SECONDS'];
  if (raw == null || raw.isEmpty) return _defaultDeadlineSeconds;
  final seconds = int.tryParse(raw.trim());
  if (seconds == null || seconds < 1) return _defaultDeadlineSeconds;
  return seconds > _maxDeadlineSeconds ? _maxDeadlineSeconds : seconds;
}

Duration _remaining(Stopwatch clock, Duration overall) {
  final left = overall - clock.elapsed;
  return left.isNegative ? Duration.zero : left;
}

String _marker(String tag) =>
    'QA0E_${tag}_${DateTime.now().microsecondsSinceEpoch.toRadixString(36)}';

String _shortId(String id) => id.length <= 10 ? id : id.substring(0, 10);

void _state(String phase, Map<String, Object?> fields) {
  print('QA_STATE ${jsonEncode({'phase': phase, ...fields})}');
}

/// A tiny change-driven observer: every host or OMP update wakes a waiter.
final class _Watch {
  _Watch(this.nowMs);

  final int Function() nowMs;
  final _updates = StreamController<void>.broadcast();

  void changed() => _updates.add(null);
  Future<void> close() => _updates.close();

  Future<T> waitFor<T>(
    String milestone,
    T? Function() inspect, {
    Duration? limit,
  }) async {
    final result = Completer<T>();
    void check() {
      if (result.isCompleted) return;
      try {
        final observed = inspect();
        if (observed != null) {
          print('QA_STATE ${jsonEncode({
            'phase': 'wait',
            'milestone': milestone,
            'outcome': 'observed',
            'elapsedMs': nowMs(),
          })}');
          result.complete(observed);
        }
      } catch (error, stack) {
        result.completeError(error, stack);
      }
    }

    final subscription = _updates.stream.listen((_) => check());
    check();
    try {
      return await result.future.timeout(
        limit ?? const Duration(seconds: 30),
        onTimeout: () => fail(
          'Deadline before $milestone (elapsedMs=${nowMs()}).',
        ),
      );
    } finally {
      await subscription.cancel();
    }
  }
}

/// Event-level evidence for one genuinely started OMP process.
final class _Run {
  _Run(this.number, this.nowMs);

  final int number;
  final int Function() nowMs;
  bool ready = false;
  bool agentStart = false;
  bool messageStart = false;
  bool firstDelta = false;
  bool messageEnd = false;
  bool transportClosed = false;
  int deltaCount = 0;
  int? firstDeltaMs;
  String? terminal;
  bool settled = false;

  void record(OmpEvent event) {
    switch (event.type) {
      case 'agent_start':
        agentStart = true;
      case 'message_start':
        messageStart = true;
      case 'message_update':
        final update = event.data['assistantMessageEvent'];
        if (update is Map && update['type'] == 'text_delta') {
          deltaCount++;
          if (!firstDelta) {
            firstDelta = true;
            firstDeltaMs = nowMs();
          }
        }
      case 'first_text_delta':
        if (!firstDelta) {
          firstDelta = true;
          firstDeltaMs = nowMs();
        }
      case 'message_end':
        messageEnd = true;
      case 'prompt_result':
        final status = event.data['status'];
        if (status is String &&
            const {'completed', 'aborted', 'error'}.contains(status)) {
          terminal = status;
          settled = event.data['sessionSettled'] == true;
        }
    }
  }

  Map<String, Object?> get evidence => {
        'run': number,
        'ready': ready,
        'agentStart': agentStart,
        'messageStart': messageStart,
        'firstDelta': firstDelta,
        'firstDeltaMs': firstDeltaMs,
        'deltaCount': deltaCount,
        'messageEnd': messageEnd,
        'terminal': terminal ?? 'none-observed',
        'settled': settled,
        'transportClosed': transportClosed,
      };
}

void main() {
  test(
    '0E host proof: pre-send fault, same-message retry with real reply, '
    'close after first delta and no auto replay on reopen',
    () async {
      final exe = Platform.environment['BOT_WORKSPACE_QA_OMP'];
      final model = Platform.environment['BOT_WORKSPACE_QA_MODEL'];
      if (exe == null || !p.isAbsolute(exe) || !File(exe).existsSync()) {
        fail('Set BOT_WORKSPACE_QA_OMP to the absolute path of the approved '
            'OMP executable.');
      }
      if (model == null || model.isEmpty) {
        fail('Set BOT_WORKSPACE_QA_MODEL to the authorized provider/model ID.');
      }

      final clock = Stopwatch()..start();
      final overall = Duration(seconds: _deadlineSeconds());
      final watch = _Watch(() => clock.elapsedMilliseconds);
      final root = await Directory.systemTemp.createTemp('bot-workspace-0e-qa-');
      final data = Directory(p.join(root.path, 'host'));
      final retryMarker = _marker('RETRY');
      final closeMarker = _marker('CLOSE');

      final runs = <_Run>[];
      var startCalls = 0;
      var realRuntimes = 0;
      OmpRuntime? runtimeToClose;
      int? closeRequestedAtMs;
      int? deltasAtClose;
      String? terminalAtClose;
      var closingHost = false;

      Future<WorkspaceController> open() async {
        closingHost = false;
        final controller = await WorkspaceController.open(
          data,
          startRuntime: (request) async {
            startCalls++;
            final number = startCalls;
            expect(p.isWithin(root.path, request.workingDirectory), isTrue,
                reason: 'child cwd stays inside the isolated fixture');

            // Controlled pre-send fault: the FIRST startup only. No OMP
            // process is created and no event is fabricated.
            if (number == 1) {
              _state('fault-injected', {
                'startCall': number,
                'kind': 'state-error-before-omp-start',
                'ompProcessCreated': false,
                'elapsedMs': clock.elapsedMilliseconds,
              });
              throw StateError(
                'QA controlled pre-send startup fault: no OMP process created',
              );
            }

            final run = _Run(number, () => clock.elapsedMilliseconds);
            runs.add(run);
            final keepHandle = number == 3; // phase B: close after first delta
            final runtime = await OmpRuntime.start(
              executable: exe,
              workingDirectory: request.workingDirectory,
              sessionDirectory: request.sessionDirectory,
              sessionId: request.sessionId,
              model: model,
              systemPrompt: request.systemPrompt,
              tools: request.tools,
              businessTools: request.businessTools,
              team: request.team,
            );
            realRuntimes++;
            run.ready = true;
            if (keepHandle) runtimeToClose = runtime;
            var closeTriggered = false;
            runtime.events.listen((event) {
              run.record(event);
              if (keepHandle && !closeTriggered && run.firstDelta) {
                closeTriggered = true;
                closeRequestedAtMs = clock.elapsedMilliseconds;
                deltasAtClose = run.deltaCount;
                terminalAtClose = run.terminal;
                // Genuine close of the QA-owned runtime, at the first delta.
                unawaited(runtime.close());
              }
              watch.changed();
            }, onDone: () {
              run.transportClosed = true;
              _state('runtime-transport', {
                ...run.evidence,
                'hostClosing': closingHost,
              });
              watch.changed();
            });
            _state('runtime-ready', {
              ...run.evidence,
              'resume': request.sessionId != null,
            });
            watch.changed();
            return runtime;
          },
        );
        controller.addListener(watch.changed);
        return controller;
      }

      ChatMessage? message(
        WorkspaceController controller,
        String botId,
        String id,
      ) => controller.messages(botId).where((m) => m.id == id).firstOrNull;

      WorkspaceController? host;
      var step = 'open';
      try {
        host = await open();
        final bot = host.bots.single;

        // ---- Phase A: controlled pre-send failure -------------------------
        step = 'pre-send-fault';
        final firstId = await host.send(
          bot.id,
          'Reply with exactly $retryMarker and nothing else. Do not call tools.',
        );
        final failed = await watch.waitFor(
          'injected pre-send fault marks the user bubble failed',
          () {
            final current = message(host!, bot.id, firstId);
            return current != null && current.status == MessageStatus.failed
                ? current
                : null;
          },
          limit: _remaining(clock, overall),
        );
        expect(failed.text.contains(retryMarker), isTrue);
        expect(runs, isEmpty,
            reason: 'the injected fault must not create a real OMP process');
        _state('pre-send-result', {
          'userStatus': failed.status.name,
          'marker': retryMarker,
          'startCalls': startCalls,
          'realRuntimes': realRuntimes,
          'detailKind': (failed.detail ?? '').isEmpty ? 'empty' : 'present',
        });

        // ---- Phase A: explicit retry of the SAME message -----------------
        step = 'same-message-retry';
        await host.retry(firstId);
        final genuine = await watch.waitFor(
          'same-message retry produced a genuine complete reply',
          () {
            if (message(host!, bot.id, firstId)?.status !=
                MessageStatus.delivered) {
              return null;
            }
            return host!.messages(bot.id)
                .where(
                  (m) =>
                      m.author == MessageAuthor.bot &&
                      m.status == MessageStatus.complete &&
                      m.text.contains(retryMarker),
                )
                .firstOrNull;
          },
          limit: _remaining(clock, overall),
        );
        final retryRun = runs.single;
        expect(retryRun.ready, isTrue);
        expect(retryRun.agentStart, isTrue);
        expect(retryRun.messageStart, isTrue);
        expect(retryRun.firstDelta, isTrue);
        expect(retryRun.messageEnd, isTrue);
        await watch.waitFor(
          'retry prompt_result completed and settled',
          () => retryRun.terminal == 'completed' && retryRun.settled
              ? true
              : null,
          limit: const Duration(seconds: 20),
        );
        expect(retryRun.terminal, 'completed');
        expect(retryRun.settled, isTrue);
        expect(message(host, bot.id, firstId)!.status, MessageStatus.delivered);
        _state('retry-result', {
          'marker': retryMarker,
          'sameMessageIdPrefix': _shortId(firstId),
          'userStatus': message(host, bot.id, firstId)!.status.name,
          'botStatus': genuine.status.name,
          'botIdPrefix': _shortId(genuine.id),
          ...retryRun.evidence,
        });

        // ---- Phase B: genuine close after first real delta ---------------
        step = 'stream-first-delta';
        final secondId = await host.send(
          bot.id,
          'Write a detailed story of at least 500 words about a lighthouse. '
          'Begin your first sentence with $closeMarker. Do not call tools.',
        );
        step = 'post-close-settled';
        final settledBubble = await watch.waitFor(
          'bubble after genuine close reached a terminal state',
          () {
            final bubble = host!.messages(bot.id)
                .where(
                  (m) =>
                      m.author == MessageAuthor.bot &&
                      m.replyToMessageId == secondId &&
                      m.text.isNotEmpty,
                )
                .firstOrNull;
            if (bubble == null) return null;
            return bubble.status == MessageStatus.interrupted ||
                    bubble.status == MessageStatus.complete
                ? bubble
                : null;
          },
          limit: _remaining(clock, overall),
        );
        final closeRun = runs.last;
        expect(closeRun.number, 3);
        expect(closeRun.firstDelta, isTrue);
        expect(runtimeToClose, isNotNull);
        expect(closeRequestedAtMs, isNotNull);
        expect(runtimeToClose!.isClosed, isTrue);
        _state('close-after-first-delta', {
          'marker': closeMarker,
          'userMessageIdPrefix': _shortId(secondId),
          'bubbleIdPrefix': _shortId(settledBubble.id),
          'bubbleTextCharsAtSettle': settledBubble.text.length,
          'deltasAtClose': deltasAtClose,
          'promptResultAtClose': terminalAtClose ?? 'none-observed',
          'closeRequestedAtMs': closeRequestedAtMs,
          'runtimeIsClosed': runtimeToClose!.isClosed,
        });
        final userAfterClose = message(host, bot.id, secondId)!;
        final textAfterClose = settledBubble.text;
        final bubbleStatusAfterClose = settledBubble.status;
        _state('post-close-state', {
          'marker': closeMarker,
          'userStatus': userAfterClose.status.name,
          'bubbleStatus': bubbleStatusAfterClose.name,
          'bubbleTextChars': textAfterClose.length,
          ...closeRun.evidence,
        });

        // ---- Reopen: no auto replay of the same bubble --------------------
        step = 'reopen-no-replay';
        final startCallsBefore = startCalls;
        final runtimesBefore = realRuntimes;
        closingHost = true;
        await host.close();
        host = await open();

        // Quiet observation window: any pending-input replay would start a
        // new runtime here, exactly as a freshly sent message does.
        await Future<void>.delayed(
          Duration(seconds: _reopenQuietSeconds),
        );
        final bubbleAfterReopen = message(host, bot.id, settledBubble.id);
        final userWithMarker = host.messages(bot.id)
            .where((m) =>
                m.author == MessageAuthor.user && m.text.contains(closeMarker))
            .length;
        final bubblesForInput = host.messages(bot.id)
            .where((m) =>
                m.author == MessageAuthor.bot && m.replyToMessageId == secondId)
            .length;
        expect(startCalls, startCallsBefore,
            reason: 'reopen must not start another runtime');
        expect(realRuntimes, runtimesBefore,
            reason: 'no new OMP process after reopen');
        expect(bubbleAfterReopen, isNotNull);
        expect(bubbleAfterReopen!.text, textAfterClose,
            reason: 'the same bubble text must not be re-generated');
        expect(bubbleAfterReopen.status, bubbleStatusAfterClose);
        expect(userWithMarker, 1,
            reason: 'the original user message must not be re-sent');
        expect(bubblesForInput, 1,
            reason: 'exactly one assistant bubble for that input');
        expect(message(host, bot.id, secondId)!.status, userAfterClose.status);
        _state('reopen-result', {
          'marker': closeMarker,
          'startCallsBefore': startCallsBefore,
          'startCallsAfter': startCalls,
          'realRuntimesBefore': runtimesBefore,
          'realRuntimesAfter': realRuntimes,
          'bubbleStatusBefore': bubbleStatusAfterClose.name,
          'bubbleStatusAfter': bubbleAfterReopen.status.name,
          'bubbleTextUnchanged': bubbleAfterReopen.text == textAfterClose,
          'userMessagesWithMarker': userWithMarker,
          'bubblesForInput': bubblesForInput,
          'autoReplayObserved': false,
        });
      } on TestFailure catch (_) {
        _state('assert-failed', {
          'step': step,
          'startCalls': startCalls,
          'realRuntimes': realRuntimes,
          'elapsedMs': clock.elapsedMilliseconds,
        });
        rethrow;
      } finally {
        closingHost = true;
        await host?.close();
        if (runtimeToClose != null && !runtimeToClose!.isClosed) {
          await runtimeToClose!.close();
        }
        await watch.close();
        await root.delete(recursive: true);
      }
    },
    timeout: Timeout(
      Duration(seconds: _deadlineSeconds() + _cleanupBufferSeconds),
    ),
  );
}
