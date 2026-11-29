/// Raw-frame helpers for nested OMP subagent wrappers. No DTOs and no copies:
/// the transport already decodes JSON into `Map<String, Object?>`.
///
/// Evidence (installed omp/19.3.0, pinned upstream cd6154cc): `subagent_event`
/// carries a full agent event under `payload.event`, e.g.
/// `{"type":"subagent_event","payload":{"id":"Lead","event":{"type":"tool_execution_start","toolCallId":"task_0_...","toolName":"task"}}}`.
/// `parentToolCallId` is the structural parent edge at every depth; dotted
/// child ids such as `Lead.Member` are display identities, not edges.
library;

final class OmpProtocol {
  const OmpProtocol._();

  static Map<String, Object?>? _map(Object? value) =>
      value is Map<String, Object?> ? value : null;

  static String? _string(Object? value) =>
      value is String && value.isNotEmpty ? value : null;

  static Map<String, Object?>? payload(Map<String, Object?> frame) =>
      _map(frame['payload']);

  /// The nested `RpcAgentEvent` inside a `subagent_event`, or null otherwise.
  static Map<String, Object?>? nestedEvent(Map<String, Object?> frame) {
    if (frame['type'] != 'subagent_event') return null;
    return _map(payload(frame)?['event']);
  }

  /// `subagent_progress` carries the child id only in `payload.progress.id`
  /// (pinned `rpc-subagents.ts` handleProgress); lifecycle/event use `payload.id`.
  static String? subagentId(Map<String, Object?> frame) {
    final body = payload(frame);
    if (frame['type'] == 'subagent_progress') {
      final fromProgress = _string(_map(body?['progress'])?['id']);
      if (fromProgress != null) return fromProgress;
    }
    return _string(body?['id']);
  }

  /// Direct structural parent tool call at any depth. Deeper ancestors must
  /// be resolved from live tool-call evidence, never from dotted child ids.
  static String? rootParentId(Map<String, Object?> frame) =>
      _string(frame['parentToolCallId']) ??
      _string(payload(frame)?['parentToolCallId']);

  static String? toolCallId(Map<String, Object?> frame) =>
      _string(frame['toolCallId']) ??
      _string(nestedEvent(frame)?['toolCallId']);

  static String? toolName(Map<String, Object?> frame) =>
      _string(frame['toolName']) ?? _string(nestedEvent(frame)?['toolName']);
}
