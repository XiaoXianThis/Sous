import 'dart:async';
import 'dart:io';

import '../../lib/runtime/omp_runtime.dart';

Future<void> main(List<String> args) async {
  if (args.length != 1 || !File(args.single).isAbsolute) {
    stderr.writeln('Usage: dart tool/probe/adapter_smoke.dart <absolute omp executable>');
    exitCode = 2;
    return;
  }
  final root = await Directory.systemTemp.createTemp('bot-workspace-rpc-');
  final work = await Directory('${root.path}/work').create();
  final sessions = await Directory('${root.path}/sessions').create();
  final peerSessions = await Directory('${root.path}/peer-sessions').create();
  OmpRuntime? runtime;
  OmpRuntime? peerRuntime;
  try {
    final calls = <String>{};
    final active = await OmpRuntime.start(
      executable: args.single,
      workingDirectory: work.path,
      sessionDirectory: sessions.path,
      businessTools: [
        OmpBusinessTool(
          name: 'workspace_probe',
          description: 'Verify the adapter by returning the supplied marker without side effects.',
          parameters: const {
            'type': 'object',
            'properties': {'marker': {'type': 'string'}},
            'required': ['marker'],
            'additionalProperties': false,
          },
          executeWithId: (arguments, id) {
            if (!calls.add(id) || arguments['marker'] != 'ADAPTER') {
              throw StateError('Bad probe callback.');
            }
            return {'verified': true};
          },
        ),
      ],
    );
    runtime = active;
    final peer = await OmpRuntime.start(
      executable: args.single,
      workingDirectory: work.path,
      sessionDirectory: peerSessions.path,
    );
    peerRuntime = peer;
    final peerDone = Completer<OmpEvent>();
    final peerSubscription = peer.events.listen((event) {
      if (event.type == 'prompt_result' && !peerDone.isCompleted) {
        peerDone.complete(event);
      }
    });
    final events = <OmpEvent>[];
    final completed = Completer<OmpEvent>();
    final subscriptions = active.events.listen((event) {
      events.add(event);
      if (event.type == 'prompt_result' && !completed.isCompleted) {
        completed.complete(event);
      }
    });
    const prompt = 'Call workspace_probe exactly once with marker ADAPTER, then reply OK.';
    const peerPrompt = 'Reply with the marker ADAPTER_PEER only.';
    final acks = await Future.wait([active.prompt(prompt), peer.prompt(peerPrompt)]);
    final ack = acks.first;
    final terminals = await Future.wait([completed.future, peerDone.future])
        .timeout(const Duration(seconds: 30));
    final terminal = terminals.first;
    final peerTerminal = terminals.last;
    await peerSubscription.cancel();
    if (peerTerminal.requestId == null || peerTerminal.requestId != acks.last['requestId'] ||
        peerTerminal.data['status'] != 'completed' || peer.sessionFile == active.sessionFile ||
        !await _hasInput(peer, peerPrompt) || await _hasInput(peer, prompt) ||
        await _hasInput(active, peerPrompt)) {
      throw StateError('No correlated independent peer session evidence.');
    }
    await subscriptions.cancel();
    final assistantEnds = events.where((event) => event.type == 'message_end' &&
        (event.data['message'] as Map?)?['role'] == 'assistant');
    final tools = events.where((event) => event.type == 'tool_execution_end' &&
        event.data['toolName'] == 'workspace_probe' && event.data['isError'] == false);
    if (ack['requestId'] == null ||
        ack['requestId'] != terminal.requestId ||
        terminal.data['status'] != 'completed' || calls.length != 1 || tools.length != 1 ||
        assistantEnds.isEmpty || assistantEnds.any((event) => event.messageId == null)) {
      throw StateError('No correlated successful model/tool/stream evidence.');
    }
    final file = active.sessionFile;
    final model = (await active.command('get_state'))['model'] as Map?;
    stdout.writeln('model=${model?['provider']}/${model?['id']} request_correlated=true '
        'assistant_messages=${assistantEnds.length} tool_callbacks=${calls.length} '
        'terminal=completed subagents=${active.capabilities.subagents} '
        'message_pages=${active.capabilities.messagePages} independent_peer_session=true');
    await active.close();
    final restored = await OmpRuntime.start(
      executable: args.single,
      workingDirectory: work.path,
      sessionDirectory: sessions.path,
      sessionId: file,
    );
    runtime = restored;
    final history = (await restored.command('get_messages'))['messages']! as List;
    if (file == null || restored.sessionFile != file ||
        !history.any((message) => message is Map && message['role'] == 'user' &&
            (message['content'] as List?)?.any((block) => block is Map && block['text'] == prompt) == true)) {
      throw StateError('Reopened session did not contain the probe input.');
    }
    stdout.writeln('same_session_file=true persisted_input=true history_count=${history.length}');
  } on Object catch (error) {
    stderr.writeln('Adapter smoke failed (${error.runtimeType}).');
    exitCode = 1;
  } finally {
    await peerRuntime?.close();
    await runtime?.close();
    await root.delete(recursive: true);
  }
}

Future<bool> _hasInput(OmpRuntime runtime, String input) async {
  final history = (await runtime.command('get_messages'))['messages'] as List;
  return history.any((message) => message is Map && message['role'] == 'user' &&
      (message['content'] as List?)?.any((block) => block is Map && block['text'] == input) == true);
}
