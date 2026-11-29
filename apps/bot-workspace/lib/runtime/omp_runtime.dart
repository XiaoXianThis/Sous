import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'omp_environment.dart';
import 'omp_prompt_failure.dart';
import 'omp_protocol.dart';
import 'omp_team.dart';
import 'omp_transport.dart';

export 'omp_prompt_failure.dart' show OmpPromptFailure;
export 'omp_transport.dart' show OmpRpcException, OmpRpcDelivery;

typedef OmpDelivery = OmpRpcDelivery;

/// A structured OMP frame. Sequence is local to this connection, not a replay
/// cursor. Native identities are never synthesized from the display text.
final class OmpEvent {
  const OmpEvent(this.type, this.data, this.sequence);

  final String type;
  final Map<String, Object?> data;
  final int sequence;

  String? get messageId => _string(data['messageId']);
  String? get requestId => type == 'prompt_result' || type == 'response'
      ? _string(data['id'])
      : null;
  String? get parentToolCallId => OmpProtocol.rootParentId(data);
  String? get subagentId => OmpProtocol.subagentId(data);
  String? get toolCallId => OmpProtocol.toolCallId(data);
  String? get toolName => OmpProtocol.toolName(data);
  Map<String, Object?>? get nestedEvent => OmpProtocol.nestedEvent(data);

  /// A safe diagnostic from a native terminal frame, not an ACK or retry verdict.
  OmpPromptFailure? get promptFailure =>
      type == 'prompt_result' ? classifyOmpPromptFailure(data) : null;
}

final class OmpCapabilities {
  const OmpCapabilities({
    required this.hostTools,
    required this.subagents,
    required this.messagePages,
    required this.imageInput,
  });

  final bool hostTools;
  final bool subagents;
  final bool messagePages;

  /// Unknown if the provider metadata does not describe its supported inputs.
  final bool? imageInput;
}

/// A trusted application callback, not a command interpreted from model prose.
/// The callback must enforce its own business scope, approvals and idempotency.
final class OmpBusinessTool {
  OmpBusinessTool({
    required this.name,
    required this.description,
    required this.parameters,
    this.execute,
    this.executeWithId,
  }) {
    if ((execute == null) == (executeWithId == null)) {
      throw ArgumentError('Supply exactly one host tool callback.');
    }
  }

  final String name;
  final String description;
  final Map<String, Object?> parameters;
  final FutureOr<Map<String, Object?>> Function(Map<String, Object?>)? execute;
  final FutureOr<Map<String, Object?>> Function(
    Map<String, Object?>,
    String toolCallId,
  )? executeWithId;

  Map<String, Object?> get _definition => {
    'name': name,
    'description': description,
    'parameters': parameters,
    'loadMode': 'essential',
  };
}

/// One OMP process for exactly one caller-owned session/work scope. OMP's
/// native tool allowlist is not a filesystem or a process sandbox.
final class OmpRuntime {
  OmpRuntime._(this._transport, this._businessTools, this._team) {
    _subscription = _transport.frames.listen(_onFrame, onDone: _onDone);
  }

  final OmpTransport _transport;
  final Map<String, OmpBusinessTool> _businessTools;
  final OmpTeam? _team;
  final _events = StreamController<OmpEvent>.broadcast();
  final _approvals = <String, ({String method, Set<String>? options})>{};
  final _toolCalls = <String, bool>{};
  final _seenToolCalls = <String>{};
  late final StreamSubscription<Map<String, Object?>> _subscription;
  late final OmpCapabilities capabilities;
  late final String? sessionFile;
  late final String? sessionIdentity;
  int _sequence = 0;
  Future<void>? _closing;

  Stream<OmpEvent> get events => _events.stream;
  bool get isClosed => _transport.isClosed;
  int get protocolVersion => _transport.protocolVersion;

  static Future<OmpRuntime> start({
    required String executable,
    required String workingDirectory,
    required String sessionDirectory,
    String? sessionId,
    String? model,
    String? systemPrompt,
    List<String> tools = const [],
    List<OmpBusinessTool> businessTools = const [],
    String? profile,
    String? managedHome,
    String? configOverlay,
    bool team = false,
  }) async {
    if (!File(executable).isAbsolute ||
        !Directory(workingDirectory).isAbsolute ||
        !Directory(sessionDirectory).isAbsolute ||
        (sessionId != null && !File(sessionId).isAbsolute)) {
      throw ArgumentError('OMP paths must be absolute.');
    }
    if (managedHome != null && (profile == null || profile.trim().isEmpty || profile.trim() == 'default')) {
      throw ArgumentError('Managed OMP home requires a named profile.');
    }
    if (team && configOverlay != null) {
      throw ArgumentError('Implementation team and research modes are mutually exclusive.');
    }
    String? overlay;
    if (configOverlay != null) {
      final file = File(configOverlay);
      if (managedHome == null || !file.isAbsolute || tools.length != 1 || tools.single != 'task' ||
          await FileSystemEntity.type(file.path, followLinks: false) != FileSystemEntityType.file) {
        throw ArgumentError('Research OMP requires a scoped task-only profile and overlay.');
      }
      final home = await Directory(managedHome).resolveSymbolicLinks();
      overlay = await file.resolveSymbolicLinks();
      final cwd = await Directory(workingDirectory).resolveSymbolicLinks();
      if (!_isWithin(home, overlay) || !_isWithin(home, cwd)) {
        throw ArgumentError('Research OMP overlay and cwd must be inside its managed home.');
      }
    }
    final processEnvironment = ompProcessEnvironment(managedHome: managedHome);
    final callbacks = <String, OmpBusinessTool>{};
    for (final tool in businessTools) {
      if (!_toolName(tool.name) ||
          tool.description.trim().isEmpty ||
          callbacks.containsKey(tool.name) ||
          tools.contains(tool.name)) {
        throw ArgumentError('Invalid or duplicate OMP host tool.');
      }
      callbacks[tool.name] = tool;
    }
    if (tools.any((name) => !_toolName(name))) {
      throw ArgumentError('Invalid OMP builtin tool name.');
    }
    final sessions = Directory(sessionDirectory);
    await sessions.create(recursive: true);
    final root = await sessions.resolveSymbolicLinks();
    final resume = sessionId == null
        ? null
        : await File(sessionId).resolveSymbolicLinks();
    if (resume != null && !_isWithin(root, resume)) {
      throw ArgumentError('OMP session is outside its session directory.');
    }
    final teamPackage = team ? await OmpTeam.prepare(
      sessionDirectory: Directory(root),
      workingDirectory: Directory(workingDirectory),
      tools: tools,
      profile: profile,
      managedHome: managedHome,
    ) : null;
    final effectivePrompt = teamPackage == null ? systemPrompt :
        [if (systemPrompt != null) systemPrompt, teamPackage.systemPrompt].join('\n\n');
    final OmpTransport transport;
    try {
      transport = await OmpTransport.start(
        executable: executable,
        workingDirectory: workingDirectory,
        arguments: [
          '--mode=rpc-ui',
          '--session-dir=$root',
          // --restore restarts interrupted work; --resume only loads history.
          if (resume != null) '--resume=$resume',
          if (profile != null) '--profile=$profile',
          if (overlay != null) '--config=$overlay',
          if (model != null) '--model=$model',
          if (effectivePrompt != null) '--append-system-prompt=$effectivePrompt',
          '--no-tools',
          if (tools.isNotEmpty) '--tools=${tools.join(',')}',
          '--no-skills',
          '--no-rules',
          '--no-context-files',
          if (teamPackage != null) ...teamPackage.arguments,
        ],
        environment: processEnvironment,
      );
    } catch (_) {
      await teamPackage?.close();
      rethrow;
    }
    final runtime = OmpRuntime._(transport, callbacks, teamPackage);
    try {
      final state = await transport.command('get_state');
      final file = _string(state['sessionFile']);
      if (file == null || !_isWithin(root, file)) {
        throw StateError('OMP did not identify its scoped session file.');
      }
      if (resume != null && !_samePath(file, resume)) {
        throw StateError('OMP did not reopen the requested session.');
      }
      final modelInfo = _asMap(state['model']);
      if (model != null && model.contains('/') &&
          '${modelInfo?['provider']}/${modelInfo?['id']}' != model) {
        // A fallback to a different provider is not consent to send it data.
        throw StateError('OMP did not select the configured provider/model.');
      }
      runtime.sessionFile = file;
      runtime.sessionIdentity = _string(state['sessionId']);
      final hostTools = await runtime._optionalCommand('set_host_tools', {
        'tools': [for (final tool in businessTools) tool._definition],
      });
      if (businessTools.isNotEmpty) {
        final registered = hostTools?['toolNames'];
        if (registered is! List ||
            registered.length != callbacks.length ||
            !registered.every(callbacks.containsKey)) {
          throw StateError('OMP did not register the requested host tools.');
        }
      }
      final subagents = await runtime._optionalCommand(
        'set_subagent_subscription',
        {'level': 'events'},
      );
      if (teamPackage != null && subagents?['level'] != 'events') {
        throw StateError('OMP did not expose native team events.');
      }
      final pages = await runtime._optionalCommand('get_messages_page', {
        'limit': 1,
      });
      final inputs = modelInfo?['input'];
      runtime.capabilities = OmpCapabilities(
        hostTools: hostTools != null,
        subagents: subagents?['level'] == 'events',
        messagePages: pages != null,
        imageInput: inputs is List ? inputs.contains('image') : null,
      );
      return runtime;
    } catch (_) {
      await runtime.close();
      rethrow;
    }
  }

  Future<Map<String, Object?>?> _optionalCommand(
    String type,
    Map<String, Object?> args,
  ) async {
    try {
      return await _transport.command(type, args);
    } on OmpRpcException catch (error) {
      if (error.delivery != OmpDelivery.rejected) rethrow;
      return null;
    }
  }

  /// Exposes state, history, input and session-scoped controls to the host,
  /// not unscoped shell execution or the ability to replace registered tools.
  Future<Map<String, Object?>> command(
    String type, [
    Map<String, Object?> args = const {},
  ]) {
    const scoped = {
      'get_state', 'get_messages', 'get_messages_page', 'get_entries',
      'get_last_assistant_text', 'get_subagents', 'get_subagent_messages',
      'get_session_stats', 'get_tree', 'get_available_models',
      'prompt', 'steer', 'follow_up', 'abort', 'abort_and_prompt',
      'abort_and_restore_queue', 'remove_queued_message',
      'cancel_subagent', 'steer_subagent', 'set_event_filter',
      'set_steering_mode', 'set_follow_up_mode', 'set_interrupt_mode',
    };
    if (!scoped.contains(type) ||
        (type == 'get_subagent_messages' && args.containsKey('sessionFile'))) {
      throw UnsupportedError('Command is not available in a scoped session.');
    }
    if (type == 'prompt' || type == 'abort_and_prompt') {
      final message = _string(args['message']);
      if (message?.trimLeft().startsWith('/') == true) {
        // Native RPC interprets leading slash commands outside the model tool
        // allowlist. Workspace chat must not invoke these builtins implicitly.
        return Future.error(const OmpRpcException(
          type: 'prompt', code: 'native_command_disabled',
          delivery: OmpDelivery.definitelyNotSent,
          message: 'Native OMP slash commands are disabled in workspace chat.',
        ));
      }
    }
    final images = args['images'];
    if (images is List && images.isNotEmpty && capabilities.imageInput == false) {
      return Future.error(OmpRpcException(
        type: type, code: 'image_input_unsupported',
        delivery: OmpDelivery.definitelyNotSent,
        message: 'The selected OMP model does not accept images.',
      ));
    }
    return _transport.command(type, args);
  }

  Future<Map<String, Object?>> prompt(
    String text, {
    String? streamingBehavior,
    List<Map<String, Object?>> images = const [],
  }) => command('prompt', {
    'message': text,
    if (streamingBehavior != null) 'streamingBehavior': streamingBehavior,
    if (images.isNotEmpty) 'images': images,
  });

  Future<Map<String, Object?>> steer(String text) =>
      command('steer', {'message': text});

  Future<Map<String, Object?>> followUp(String text) =>
      command('follow_up', {'message': text});

  Future<Map<String, Object?>> abort() => command('abort');

  /// Null cancels; a confirm requires bool, a select/input/editor a string.
  /// A reply may only address a pending native request on this connection.
  Future<void> respondApproval(String id, Object? value) async {
    final approval = _approvals[id];
    if (approval == null) throw StateError('No pending OMP approval.');
    final payload = switch ((approval.method, value)) {
      (_, null) => {'cancelled': true},
      ('confirm', bool confirmed) => {'confirmed': confirmed},
      ('select', String response) when approval.options?.contains(response) == true =>
        {'value': response},
      ('input' || 'editor', String response) => {'value': response},
      _ => throw ArgumentError('Invalid OMP approval response.'),
    };
    _approvals.remove(id);
    _transport.send({'type': 'extension_ui_response', 'id': id, ...payload});
  }

  void _onFrame(Map<String, Object?> frame) {
    final type = _string(frame['type']);
    if (type == null || _events.isClosed) return;
    switch (type) {
      case 'extension_ui_request':
        final id = _string(frame['id']);
        final method = _string(frame['method']);
        if (id != null && method == 'select') {
          final options = frame['options'];
          if (options is List) {
            _approvals[id] = (method: 'select', options: options.whereType<String>().toSet());
          }
        } else if (id != null && method != null &&
            const {'confirm', 'input', 'editor'}.contains(method)) {
          _approvals[id] = (method: method, options: null);
        } else if (method == 'cancel') {
          _approvals.remove(frame['targetId']);
        }
      case 'host_tool_call':
        unawaited(_runTool(frame));
      case 'host_tool_cancel':
        final id = _string(frame['targetId']);
        if (id != null && _toolCalls.containsKey(id)) _toolCalls[id] = false;
    }
    final error = type == 'prompt_result' ? frame['error'] : null;
    final data = error == null ? frame : {
      ...frame,
      // Provider diagnostics may contain request data. The host only needs
      // structured evidence, never the provider's raw text or other metadata.
      'error': Map<String, Object?>.unmodifiable({
        if (error is Map && error['httpStatus'] is int)
          'httpStatus': error['httpStatus'],
        if (error is Map && error['code'] == 'cost_cap') 'code': 'cost_cap',
      }),
    };
    _events.add(OmpEvent(type, Map.unmodifiable(data), ++_sequence));
  }

  Future<void> _runTool(Map<String, Object?> frame) async {
    final id = _string(frame['id']);
    if (id == null || isClosed || _closing != null || !_seenToolCalls.add(id)) {
      return;
    }
    _toolCalls[id] = true;
    var failed = false;
    String text;
    try {
      final tool = _businessTools[frame['toolName']];
      final arguments = _asMap(frame['arguments']);
      final toolCallId = _string(frame['toolCallId']);
      if (tool == null || arguments == null || toolCallId == null) {
        throw StateError('Unregistered or malformed OMP host tool call.');
      }
      final callback = tool.executeWithId;
      final result = await (callback != null
          ? callback(Map.unmodifiable(arguments), toolCallId)
          : tool.execute!(Map.unmodifiable(arguments)));
      text = jsonEncode(result);
    } catch (_) {
      // Do not expose application exception details or credentials to the model.
      failed = true;
      text = 'Host tool failed.';
    }
    if (_toolCalls.remove(id) != true || isClosed || _closing != null) return;
    try {
      _transport.send({
        'type': 'host_tool_result',
        'id': id,
        'isError': failed,
        'result': {'content': [{'type': 'text', 'text': text}]},
      });
    } on OmpRpcException {
      // The caller must reconcile after a lost transport. Never run it again.
    }
  }

  void _onDone() {
    _approvals.clear();
    _toolCalls.clear();
    _seenToolCalls.clear();
    unawaited(_events.close());
  }

  Future<void> close() => _closing ??= _close();

  Future<void> _close() async {
    try {
      await _transport.close();
    } finally {
      await _subscription.cancel();
      _onDone();
      await _team?.close();
    }
  }
}

String? _string(Object? value) => value is String ? value : null;
Map<String, Object?>? _asMap(Object? value) =>
    value is Map<String, Object?> ? value : null;

bool _toolName(String value) {
  if (value.isEmpty) return false;
  bool letter(int code) => (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
  if (!letter(value.codeUnitAt(0))) return false;
  for (var i = 1; i < value.length; i++) {
    final code = value.codeUnitAt(i);
    if (!letter(code) && (code < 48 || code > 57) && code != 45 && code != 95) {
      return false;
    }
  }
  return true;
}

String _comparablePath(String value) => Platform.isWindows
    ? value.replaceAll('\\', '/').toLowerCase()
    : value;

bool _samePath(String left, String right) =>
    _comparablePath(left) == _comparablePath(right);

bool _isWithin(String directory, String file) {
  final base = _comparablePath(directory);
  return _comparablePath(file).startsWith(base.endsWith('/') ? base : '$base/');
}
