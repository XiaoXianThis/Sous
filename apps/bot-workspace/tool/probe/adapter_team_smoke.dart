import 'dart:async';
import 'dart:io';

import '../../lib/runtime/omp_runtime.dart';

Future<void> main(List<String> args) async {
  if (args.length != 1 || !File(args.single).isAbsolute) {
    stderr.writeln('Usage: dart tool/probe/adapter_team_smoke.dart <absolute omp executable>');
    exitCode = 2;
    return;
  }
  final root = await Directory.systemTemp.createTemp('bot-workspace-team-');
  final work = await Directory('${root.path}/work').create();
  final sessions = await Directory('${root.path}/sessions').create();
  OmpRuntime? runtime;
  try {
    final active = await OmpRuntime.start(
      executable: args.single,
      workingDirectory: work.path,
      sessionDirectory: sessions.path,
      team: true,
      tools: const ['read', 'edit', 'write', 'bash', 'grep', 'find', 'task'],
    );
    runtime = active;
    final model = (await active.command('get_state'))['model'] as Map?;
    final rootCalls = <String>{};
    final nestedCalls = <String, String>{};
    final started = <String, (String, String)>{};
    final completed = <String>{};
    String? terminalRequest;
    final done = Completer<bool>();
    final subscription = active.events.listen((frame) {
      final data = frame.data;
      final call = frame.toolCallId;
      if (call != null && frame.toolName == 'task') {
        if (frame.type == 'tool_execution_start') rootCalls.add(call);
        final agent = frame.subagentId;
        if (frame.nestedEvent?['type'] == 'tool_execution_start' && agent != null) {
          nestedCalls[call] = agent;
        }
      }
      final payload = data['payload'];
      final id = frame.subagentId;
      final parent = frame.parentToolCallId;
      if (frame.type == 'subagent_lifecycle' && id != null && parent != null &&
          payload is Map && payload['agent'] is String) {
        if (payload['status'] == 'started') {
          started[id] = (payload['agent'] as String, parent);
        } else if (payload['status'] == 'completed') {
          completed.add(id);
        }
      }
      if (frame.type == 'prompt_result' && !done.isCompleted) {
        terminalRequest = frame.requestId;
        if (data['status'] != 'completed') {
          done.complete(false);
        } else if (data['sessionSettled'] == true) {
          done.complete(true);
        }
      }
      if (frame.type == 'session_settled' && terminalRequest != null && !done.isCompleted) {
        done.complete(true);
      }
    }, onDone: () {
      if (!done.isCompleted) done.complete(false);
    });
    final ack = await active.prompt('Delegate one native task to workspace-lead. Ask that lead to delegate one '
        'native task to workspace-member; member replies WORKSPACE_TEAM_PROBE without reading '
        'or modifying files. Wait for both results, then report completion.');
    final settled = await done.future.timeout(const Duration(seconds: 45));
    await subscription.cancel();
    final edges = started.entries.where((node) {
      final (role, call) = node.value;
      if (role != 'workspace-member' || !completed.contains(node.key)) return false;
      final lead = nestedCalls[call];
      final leadData = started[lead];
      return lead != null && completed.contains(lead) && leadData != null &&
          leadData.$1 == 'workspace-lead' && rootCalls.contains(leadData.$2);
    }).length;
    if (!settled || terminalRequest == null || terminalRequest != ack['requestId'] ||
        edges == 0 || !await work.list().isEmpty) {
      throw StateError('No completed two-level native team outside the delivery tree.');
    }
    stdout.writeln('model=${model?['provider']}/${model?['id']} '
        'nested_completed_edges=$edges delivery_tree_unchanged=true');
  } on Object catch (error) {
    stderr.writeln('Team adapter smoke failed (${error.runtimeType}).');
    exitCode = 1;
  } finally {
    await runtime?.close();
    await root.delete(recursive: true);
  }
}
