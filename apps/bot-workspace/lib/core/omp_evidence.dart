/// Pure readers for native OMP evidence frames.
///
/// Inputs are raw JSON-shaped maps from RPC stdout. No runtime/Flutter model,
/// PID, request id, display order or prose inference is used: when a required
/// structured field is absent the reader returns no evidence (or an explicit
/// `unknown` marker), never a guessed identity, status, ancestry or result.
///
/// Shape sources, pinned upstream commit
/// `cd6154cc75af80ac117b3b9bc4e20e0884ae5886` (checked local copy under
/// `work/tmp/omp-research/oh-my-pi`):
/// - `get_subagents` response data: `modes/rpc/rpc-types.ts:421-434,538-543`;
///   status values: `task/task-details.ts:211-218`; parent reference:
///   `task/session-observer-registry.ts:10-32`.
/// - subagent event frames: `modes/rpc/rpc-subagents.ts:196-259`,
///   `task/session-observer-registry.ts:10-40`, `task/types.ts:32-35`.
/// - native read result: `tools/read.ts:1133,1744-1784,3181-3197` and
///   `tools/details/read.ts:14-55`; error results: `agent-loop.ts:3851-3891`.
/// - stamped message frames: `modes/rpc/rpc-session-events.ts:117-134`;
///   frame fields: `packages/agent/src/types.ts:1397-1400`;
///   delta/error fields: `packages/ai/src/types.ts:1864-1884`;
///   final stop reason: `packages/ai/src/types.ts:1481`.
/// - terminal tool frame: `packages/agent/src/types.ts:1405`,
///   `modes/rpc/wire/rpc-wire.generated.ts:975-981`, bash tool name/result:
///   `tools/bash.ts:858,1382-1485`, result error flag: `tools/tool-result.ts:91-100`.
///
/// Product boundaries: work/specs/bot-workspace/design.md lines 22-26 and
/// work/specs/bot-workspace/tasks.md lines 29-35.
library;

/// Marked only when the upstream status field is absent; never an inferred
/// lifecycle state.
const String ompUnknownPhase = 'unknown';

/// Upper bound on a tool result excerpt kept for display.
const int ompToolExcerptMaxRunes = 240;

/// One structured subagent record: a `get_subagents` row or a `subagent_*`
/// frame. Evidence fields are copied from upstream structured keys only.
final class OmpTaskEvidence {
  const OmpTaskEvidence({
    required this.id,
    this.parentId,
    this.parentToolCallId,
    this.sessionFile,
    this.nestedEventType,
    this.nestedToolName,
    this.nestedToolCallId,
    required this.title,
    required this.phase,
    this.detail,
    this.parentUnresolved = false,
  });

  /// Upstream subagent id, unique inside its parent session only.
  final String id;

  /// Exact id of a parent row in the same snapshot, otherwise null.
  ///
  /// Upstream `parentToolCallId` is normally in the tool-call id namespace;
  /// it is promoted here only on an exact id match inside one batch.
  final String? parentId;

  /// Raw upstream parent reference, retained even when it cannot be resolved.
  final String? parentToolCallId;

  /// Source session file carried by lifecycle/progress payloads.
  final String? sessionFile;

  /// Nested child-session event type, when a `subagent_event` carries one.
  final String? nestedEventType;

  /// Tool name of a nested `tool_execution_start`, when present.
  final String? nestedToolName;

  /// Tool call id from a nested `tool_execution_start`: the reference a
  /// grandchild's `parentToolCallId` may point at, across time windows.
  final String? nestedToolCallId;

  /// Short upstream label (`description`, `task`, then `agent` name).
  final String title;

  /// Upstream `status` verbatim (`started` normalised upstream to `running`),
  /// or [ompUnknownPhase] when no status was carried.
  final String phase;

  /// Optional upstream `assignment` (or a task not already used as title).
  final String? detail;

  /// True when a parent reference exists but no exact parent id is known.
  final bool parentUnresolved;
}

/// One assistant message frame, keyed by the RPC-stamped `messageId`.
final class OmpMessageEvidence {
  const OmpMessageEvidence({
    required this.id,
    required this.text,
    required this.ended,
    required this.interrupted,
    this.isDelta = false,
  });

  /// Stable id stamped by RPC, shared by start/update/end of one message.
  final String id;

  /// Structured text carried by this frame: the assembled `message.content`
  /// snapshot when present (replace the bubble), otherwise a `text_delta`
  /// increment or a `text_end` block from the delta projection.
  final String text;

  /// True only for a `message_end` frame.
  final bool ended;

  /// True only from an explicit upstream `error`/`stopReason` signal.
  final bool interrupted;

  /// True only for a `text_delta` increment without a full snapshot.
  ///
  /// Only this shape should be accumulated; every other [text] value is a
  /// replacement for the bubble's current content.
  final bool isDelta;
}

Map<String, Object?>? _object(Object? value) =>
    value is Map<String, Object?> ? value : null;

String? _text(Object? value) {
  if (value is! String || value.trim().isEmpty) return null;
  return value;
}

String? _firstText(List<Object?> values) {
  for (final value in values) {
    final text = _text(value);
    if (text != null) return text;
  }
  return null;
}

String _joinedText(Map<String, Object?> message) {
  final content = message['content'];
  if (content is! List<Object?>) return '';
  final buffer = StringBuffer();
  for (final block in content) {
    final part = _object(block);
    if (part == null || _text(part['type']) != 'text') continue;
    final text = _text(part['text']);
    if (text != null) buffer.write(text);
  }
  return buffer.toString();
}

bool _abnormal(String? reason) =>
    reason == 'aborted' || reason == 'error';

/// Reads a `get_subagents` response `data` object into task evidence rows.
///
/// Rows without a usable `id` or outside `data.subagents` are dropped. Fields
/// are copied verbatim from structured keys: `id`, `description`/`task`,
/// `status` (or `progress.status`), `assignment`, and a parent only on an
/// exact id match inside this batch. Ordering, agent names, tool call ids
/// from another namespace and message text never become parents. An
/// unresolved `parentToolCallId` is retained alongside parentUnresolved.
List<OmpTaskEvidence> parseTaskSnapshot(Map<String, Object?> data) {
  final list = data['subagents'];
  if (list is! List<Object?>) return const <OmpTaskEvidence>[];

  final rows = <Map<String, Object?>>[];
  for (final item in list) {
    final row = _object(item);
    if (row == null || _text(row['id']) == null) continue;
    rows.add(row);
  }
  final ids = <String>{for (final row in rows) _text(row['id'])!};

  return <OmpTaskEvidence>[
    for (final row in rows)
      OmpTaskEvidence(
        id: _text(row['id'])!,
        parentId: _resolvedParent(row, ids),
        parentToolCallId: _text(row['parentToolCallId']),
        parentUnresolved: _text(row['parentToolCallId']) != null &&
            _resolvedParent(row, ids) == null,
        sessionFile: _text(row['sessionFile']),
        title: _firstText(<Object?>[row['description'], row['task']]) ?? '',
        phase: _text(row['status']) ??
            _text(_object(row['progress'])?['status']) ??
            ompUnknownPhase,
        detail: _detail(row),
      ),
  ];
}

String? _resolvedParent(Map<String, Object?> row, Set<String> ids) {
  final reference = _text(row['parentToolCallId']);
  if (reference == null || !ids.contains(reference)) return null;
  return reference == _text(row['id']) ? null : reference;
}

/// Reads one `subagent_lifecycle`, `subagent_progress` or `subagent_event`
/// frame by its own `data['type']` (RPC puts the type in the same raw map).
///
/// Lifecycle/progress payload fields follow `session-observer-registry.ts`
/// (id only on lifecycle; progress carries the id and authoritative status).
/// `subagent_event` carries only an id plus a nested child-session event; it
/// yields an explicit unknown phase and no invented title. Nested
/// `tool_execution_start` call ids are retained so a later child's
/// `parentToolCallId` can be correlated without overlapping time windows.
OmpTaskEvidence? parseTaskEvent(Map<String, Object?> data) {
  final type = _text(data['type']);
  final payload = _object(data['payload']);
  if (payload == null) return null;

  if (type == 'subagent_lifecycle' || type == 'subagent_progress') {
    final progress = _object(payload['progress']);
    final id = _text(payload['id']) ?? _text(progress?['id']);
    if (id == null) return null;
    final parent = _text(payload['parentToolCallId']);
    final rawStatus = type == 'subagent_lifecycle'
        ? _text(payload['status'])
        : _text(progress?['status']);
    return OmpTaskEvidence(
      id: id,
      parentToolCallId: parent,
      parentUnresolved: parent != null,
      sessionFile: _text(payload['sessionFile']),
      title: _firstText(<Object?>[
            payload['description'],
            progress?['description'],
            payload['task'],
            payload['agent'],
          ]) ??
          '',
      phase: type == 'subagent_lifecycle' && rawStatus == 'started'
          ? 'running'
          : rawStatus ?? ompUnknownPhase,
      detail: _detail(payload) ??
          (progress == null ? null : _detail(progress)),
    );
  }

  if (type == 'subagent_event') {
    final id = _text(payload['id']);
    if (id == null) return null;
    final nested = _object(payload['event']);
    final nestedType = nested == null ? null : _text(nested['type']);
    final started = nestedType == 'tool_execution_start';
    return OmpTaskEvidence(
      id: id,
      title: '',
      phase: ompUnknownPhase,
      nestedEventType: nestedType,
      nestedToolName: started ? _text(nested!['toolName']) : null,
      nestedToolCallId: started ? _text(nested!['toolCallId']) : null,
    );
  }

  return null;
}

String? _detail(Map<String, Object?> row) {
  final assignment = _text(row['assignment']);
  if (assignment != null) return assignment;
  final task = _text(row['task']);
  final title = _firstText(<Object?>[row['description'], row['task']]);
  if (task != null && task != title) return task;
  return null;
}

/// Reads a stamped assistant message frame.
///
/// [messageId] is a caller-supplied correlation for frames without a stamp;
/// it never overrides the frame's own `messageId`. `agent_end`, pauses and
/// `prompt_result` are request/run level and are deliberately not converted
/// into per-message evidence here: their ids and statuses cannot prove which
/// bubble ended. Non-assistant messages and frames without an id return null.
OmpMessageEvidence? parseMessageEvidence(
  String eventType,
  Map<String, Object?> data, {
  String? messageId,
}) {
  if (eventType != 'message_start' &&
      eventType != 'message_update' &&
      eventType != 'message_end') {
    return null;
  }
  final id = _text(data['messageId']) ?? _text(messageId);
  if (id == null) return null;
  final message = _object(data['message']);
  if (message == null || _text(message['role']) != 'assistant') return null;

  var text = '';
  var interrupted = false;
  var isDelta = false;
  if (eventType == 'message_update') {
    final event = _object(data['assistantMessageEvent']);
    final subtype = event == null ? null : _text(event['type']);
    if (subtype == 'error' &&
        _abnormal(_text(event!['reason']) ??
            _text(_object(event['error'])?['stopReason']))) {
      interrupted = true;
    }
    // Full-mode updates carry an accumulated snapshot: replace the bubble.
    // Only a delta projection with no snapshot is an increment to append.
    final snapshot = _joinedText(message);
    if (snapshot.isNotEmpty) {
      text = snapshot;
    } else if (subtype == 'text_delta') {
      text = _text(event!['delta']) ?? '';
      isDelta = true;
    } else if (subtype == 'text_end') {
      text = _text(event!['content']) ?? '';
    }
  } else {
    text = _joinedText(message);
    if (eventType == 'message_end' &&
        _abnormal(_text(message['stopReason']))) {
      interrupted = true;
    }
  }

  return OmpMessageEvidence(
    id: id,
    text: text,
    ended: eventType == 'message_end',
    interrupted: interrupted,
    isDelta: isDelta,
  );
}

/// Returns a bounded, single-line excerpt only for a terminal, successful
/// native `bash` or `read` execution. Everything else yields null: no start/
/// update frame, no other tool, no missing tool call id, any error flag,
/// failed bash exit/cancel/timeout/background job, a read without structured
/// file content, or absent text content. The excerpt is display data, not
/// proof that a change was applied or that a file still holds these bytes.
String? parseToolVerification(String eventType, Map<String, Object?> data) {
  if (eventType != 'tool_execution_end' ||
      _text(data['toolCallId']) == null ||
      data['isError'] == true) {
    return null;
  }
  final toolName = _text(data['toolName']);
  if (toolName != 'bash' && toolName != 'read') return null;
  final result = _object(data['result']);
  if (result == null || result['isError'] == true) return null;

  final details = _object(result['details']);
  if (details != null && toolName == 'bash') {
    final exitCode = details['exitCode'];
    if (exitCode is num && exitCode != 0) return null;
    if (details['cancelled'] == true || details['timedOut'] == true) {
      return null;
    }
    final asyncState = _object(details['async']);
    if (asyncState != null && _text(asyncState['state']) == 'running') {
      return null;
    }
  }

  final content = result['content'];
  if (content is! List<Object?>) return null;
  final buffer = StringBuffer();
  for (final block in content) {
    final part = _object(block);
    if (part == null || _text(part['type']) != 'text') continue;
    final text = _text(part['text']);
    if (text != null) buffer.write(text);
  }
  if (buffer.isEmpty) return null;
  if (toolName == 'read') {
    if (details == null ||
        details['isError'] == true ||
        details['isDirectory'] == true) {
      return null;
    }
    final notes = details['notes'];
    if (notes is List<Object?> && notes.isNotEmpty) return null;
    // A notice-only result (missing file, out-of-range line, directory
    // listing) has text but no structured file window; it is not a read of
    // present content. `displayContent` is the tool's plain-text view of the
    final display = _object(details['displayContent']);
    if (display == null || display['startLine'] is! num) return null;
    final shown = _text(display['text']);
    if (shown == null) return null;
    return _excerpt(shown);
  }
  return _excerpt(buffer.toString());
}

String? _excerpt(String raw) {
  final buffer = StringBuffer();
  var wrote = false;
  var pendingSpace = false;
  for (final rune in raw.runes) {
    if (rune <= 0x20 || rune == 0x7f) {
      if (wrote) pendingSpace = true;
      continue;
    }
    if (pendingSpace) {
      buffer.write(' ');
      pendingSpace = false;
    }
    buffer.writeCharCode(rune);
    wrote = true;
  }
  final visible = buffer.toString();
  if (visible.isEmpty) return null;
  final runes = visible.runes;
  if (runes.length <= ompToolExcerptMaxRunes) return visible;
  final kept = String.fromCharCodes(runes.take(ompToolExcerptMaxRunes - 1));
  return '$kept…';
}
