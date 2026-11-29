import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

/// Maximum UTF-8 size of one physical NDJSON line, including its newline.
const int ompMaxFrameBytes = 1024 * 1024;

/// Maximum UTF-8 size of one logical frame after v2 (re)assembly.
const int ompMaxReassembledBytes = 64 * 1024 * 1024;

const int _rpcChunkPayloadBytes = 256 * 1024;
const int _maxChunkCount = ompMaxReassembledBytes ~/ _rpcChunkPayloadBytes;
const int _maxChunkIdLength = 128;
const int _maxSafeInteger = 9007199254740991;

const Utf8Decoder _lenientUtf8 = Utf8Decoder(allowMalformed: true);
const Utf8Decoder _strictUtf8 = Utf8Decoder();

/// How far a command got before a failure was observed.
///
/// This describes observable handoff, not what the child may have done
/// internally.
enum OmpRpcDelivery {
  /// No bytes were handed to the child's stdin. A caller may retry safely.
  definitelyNotSent,

  /// The child sent an authoritative `response` frame with `success: false`.
  rejected,

  /// Bytes were handed to stdin, but no authoritative response arrived.
  /// The child may or may not have acted; do not retry automatically.
  unknown,
}

/// A transport-level or authoritative RPC failure.
///
/// [message] is assembled from local state only (codes, counts, exit status).
/// Child diagnostics, environment values and raw frame contents are never
/// copied into it, so it is safe to surface in logs or UI.
class OmpRpcException implements Exception {
  const OmpRpcException({
    required this.type,
    required this.code,
    required this.delivery,
    required this.message,
    this.requestId,
  });

  /// Command type for command failures, `transport` for lifecycle failures.
  final String type;

  /// Stable machine-readable reason: `start_failed`, `closed`,
  /// `write_failed`, `timeout`, `process_exit`, `stream_closed`,
  /// `stdin_error`, `rpc_error`.
  final String code;

  final OmpRpcDelivery delivery;

  /// Safe, non-secret description.
  final String message;

  /// Request id when the failure belongs to a specific command.
  final String? requestId;

  @override
  String toString() =>
      'OmpRpcException(code: $code, delivery: ${delivery.name}, '
      'type: $type${requestId == null ? '' : ', requestId: $requestId'}): $message';
}

class _FrameWriteFailure implements Exception {
  const _FrameWriteFailure(this.sentAny);

  /// True when at least one physical line was already accepted by stdin.
  final bool sentAny;
}

class _PendingRequest {
  _PendingRequest({required this.type, required this.completer});

  final String type;
  final Completer<Map<String, Object?>> completer;
  Timer? timer;

  /// True once part or all of the frame was accepted by the stdin sink.
  bool written = false;
}

class _ChunkAssembly {
  _ChunkAssembly({
    required this.chunkId,
    required this.count,
    required this.byteLength,
  });

  final String chunkId;
  final int count;
  final int byteLength;
  int nextIndex = 0;
  int receivedBytes = 0;
  final List<List<int>> chunks = <List<int>>[];
}

/// A shell-free, line-delimited JSON stdio transport for an OMP child.
///
/// The integrator owns the executable path, working directory, session
/// arguments and the environment allowlist. No parent environment, shell or
/// implicit credential discovery is performed here.
class OmpTransport {
  OmpTransport._(this._process)
      : _stdin = _process.stdin,
        _framesController = StreamController<Map<String, Object?>>.broadcast(
          sync: true,
        );

  /// Per-command response deadline. Each command owns its own timer.
  static const Duration commandTimeout = Duration(seconds: 30);

  static const Duration _readyTimeout = Duration(seconds: 30);
  static const Duration _closeGrace = Duration(seconds: 2);
  static const Duration _killGrace = Duration(seconds: 3);

  /// Start [executable] with [arguments] in [workingDirectory].
  ///
  /// Both paths must be absolute. [environment] is the complete, allowlisted
  /// environment passed to the child; nothing is inherited implicitly.
  /// Include any system variables the child needs (for example `SystemRoot`,
  /// `PATH` or `HOME`) explicitly in that map.
  ///
  /// Waits for `ready`, then negotiates protocol v2 atomically. An explicit
  /// rejection leaves the transport on v1; a missing ready frame or a lost
  /// negotiation response fails startup and reaps the child.
  static Future<OmpTransport> start({
    required String executable,
    required String workingDirectory,
    required List<String> arguments,
    Map<String, String> environment = const {},
  }) async {
    if (!_isAbsolute(executable)) {
      throw ArgumentError.value(executable, 'executable', 'must be absolute');
    }
    if (!_isAbsolute(workingDirectory)) {
      throw ArgumentError.value(
        workingDirectory,
        'workingDirectory',
        'must be absolute',
      );
    }

    Process process;
    try {
      process = await Process.start(
        executable,
        arguments,
        workingDirectory: workingDirectory,
        environment: Map<String, String>.from(environment),
        includeParentEnvironment: false,
        runInShell: false,
      );
    } catch (_) {
      // Never echo the executable, argv, environment or upstream error text.
      throw OmpRpcException(
        type: 'transport',
        code: 'start_failed',
        delivery: OmpRpcDelivery.definitelyNotSent,
        message: 'Could not start OMP child process',
      );
    }
    final transport = OmpTransport._(process);
    transport._listen();
    try {
      await transport._negotiate();
    } catch (_) {
      await transport.close();
      rethrow;
    }
    return transport;
  }

  /// Every decoded child frame, in wire order, including `response` frames
  /// and frames reassembled from v2 chunks. Request completion remains
  /// authoritative; this stream is for mapping events as they arrive.
  Stream<Map<String, Object?>> get frames => _framesController.stream;

  bool get isClosed => _closed;

  /// `2` when v2 negotiation succeeded, otherwise `1`.
  int get protocolVersion => _protocolVersion;

  /// Send a command frame and complete with its authoritative `response`.
  ///
  /// The result map contains the response envelope, any `data` fields
  /// flattened on top, and always a `requestId` key, even when the native
  /// response carries no `data`. Use that id to correlate `prompt_result`.
  Future<Map<String, Object?>> command(
    String type, [
    Map<String, Object?> args = const {},
  ]) {
    if (_closed || _exitCode != null) {
      return Future<Map<String, Object?>>.error(OmpRpcException(
        type: type,
        code: 'closed',
        delivery: OmpRpcDelivery.definitelyNotSent,
        message: 'Command was not handed to the child: transport is closed',
      ));
    }

    final id = 'req_${++_nextRequestId}';
    final completer = Completer<Map<String, Object?>>();
    final pending = _PendingRequest(type: type, completer: completer);
    _pending[id] = pending;
    pending.timer = Timer(commandTimeout, () {
      final current = _pending.remove(id);
      if (current == null) return;
      _fail(
        id,
        current,
        code: 'timeout',
        message: 'No response within ${commandTimeout.inSeconds}s',
      );
    });

    try {
      pending.written = _writeFrame(<String, Object?>{
        ...args,
        'type': type,
        'id': id,
      });
    } on _FrameWriteFailure catch (failure) {
      pending.written = failure.sentAny;
      final current = _pending.remove(id);
      current?.timer?.cancel();
      if (!completer.isCompleted) {
        completer.completeError(OmpRpcException(
          type: type,
          code: 'write_failed',
          delivery: failure.sentAny
              ? OmpRpcDelivery.unknown
              : OmpRpcDelivery.definitelyNotSent,
          message: 'Command was not fully handed to the child stdin',
          requestId: id,
        ));
      }
    }
    return completer.future;
  }

  /// Send a non-request frame (for example an approval response).
  ///
  /// No id is generated and no response is awaited. Approval frames keep the
  /// id supplied by the caller so they correlate with the child's request.
  void send(Map<String, Object?> frame) {
    if (_closed || _exitCode != null) {
      throw OmpRpcException(
        type: _frameType(frame),
        code: 'closed',
        delivery: OmpRpcDelivery.definitelyNotSent,
        message: 'Frame was not handed to the child: transport is closed',
      );
    }
    try {
      _writeFrame(frame);
    } on _FrameWriteFailure catch (failure) {
      throw OmpRpcException(
        type: _frameType(frame),
        code: 'write_failed',
        delivery: failure.sentAny
            ? OmpRpcDelivery.unknown
            : OmpRpcDelivery.definitelyNotSent,
        message: 'Frame was not fully handed to the child stdin',
      );
    }
  }

  /// Stop accepting work, drain the child, then escalate to a direct kill.
  /// Idempotent: repeated calls return the same future.
  Future<void> close() {
    final existing = _closeFuture;
    if (existing != null) return existing;
    _closed = true;
    _completeReadyError('closed', 'Transport closed before ready');
    _failAll('closed', 'Transport closed before a response arrived');
    final future = _closeChild();
    _closeFuture = future;
    return future;
  }

  final Process _process;
  final IOSink _stdin;
  final StreamController<Map<String, Object?>> _framesController;
  late final StreamSubscription<List<int>> _stdoutSub;
  late final StreamSubscription<List<int>> _stderrSub;

  final Map<String, _PendingRequest> _pending = <String, _PendingRequest>{};
  final Completer<void> _ready = Completer<void>();

  List<int> _lineBuffer = <int>[];
  int _nextRequestId = 0;
  int _nextChunkId = 0;
  int _protocolVersion = 1;
  bool _closed = false;
  bool _stdoutDone = false;
  bool _discardingLine = false;
  int? _exitCode;
  int _stderrBytes = 0;
  int _stderrLines = 0;
  int _invalidFrames = 0;
  _ChunkAssembly? _chunks;
  Future<void>? _closeFuture;

  void _listen() {
    _stdoutSub = _process.stdout.listen(
      _onStdoutBytes,
      onError: (_) {
        _stdoutDone = true;
        _completeReadyError(
          'stream_error',
          'OMP stdout failed before ready',
        );
        _failAll('stream_error', 'OMP stdout failed before a response arrived');
        _maybeCloseFrames();
      },
      onDone: _onStdoutDone,
    );

    // Drain stderr so the child never blocks on a full pipe. Only counts are
    // retained; bytes are never decoded into logs or exceptions.
    _stderrSub = _process.stderr.listen(
      (bytes) {
        _stderrBytes += bytes.length;
        for (final byte in bytes) {
          if (byte == 10) _stderrLines++;
        }
      },
      onError: (_) {},
      onDone: () {},
    );

    unawaited(
      _process.exitCode.then(
        _onExit,
        onError: (Object _) => _onExit(-1),
      ),
    );
    unawaited(
      _stdin.done.then(
        (_) => _onStdinDone(null),
        onError: (Object error) => _onStdinDone(error),
      ),
    );
  }

  Future<void> _negotiate() async {
    await _ready.future.timeout(
      _readyTimeout,
      onTimeout: () {
        throw OmpRpcException(
          type: 'transport',
          code: 'timeout',
          delivery: OmpRpcDelivery.definitelyNotSent,
          message:
              'No ready frame within ${_readyTimeout.inSeconds}s ${_diagnostics()}',
        );
      },
    );
    try {
      final response = await command(
        'negotiate_protocol',
        <String, Object?>{'protocolVersion': 2},
      );
      final data = response['data'];
      if (response['success'] == true &&
          response['command'] == 'negotiate_protocol' &&
          data is Map<String, Object?> &&
          data['protocolVersion'] == 2) {
        _protocolVersion = 2;
      }
    } on OmpRpcException catch (error) {
      if (error.delivery != OmpRpcDelivery.rejected) rethrow;
      // Explicit rejection: stay on v1 framing.
    }
  }

  void _onStdoutBytes(List<int> bytes) {
    var start = 0;
    while (start < bytes.length) {
      final newline = bytes.indexOf(10, start);
      if (newline < 0) {
        _appendLinePart(bytes, start, bytes.length);
        return;
      }
      _appendLinePart(bytes, start, newline);
      start = newline + 1;
      if (_discardingLine) {
        _discardingLine = false;
        _lineBuffer = <int>[];
        continue;
      }
      if (_lineBuffer.isEmpty) continue;
      if (_lineBuffer.last == 13) _lineBuffer.removeLast();
      final line = _lineBuffer;
      _lineBuffer = <int>[];
      if (line.isNotEmpty) _onLineBytes(line);
    }
  }

  void _appendLinePart(List<int> bytes, int start, int end) {
    if (_discardingLine || end <= start) return;
    _lineBuffer.addAll(bytes.getRange(start, end));
    if (_lineBuffer.length > ompMaxFrameBytes) {
      _lineBuffer = <int>[];
      _discardingLine = true;
      _invalidFrames++;
    }
  }

  void _onLineBytes(List<int> bytes) {
    Object? decoded;
    try {
      decoded = jsonDecode(_lenientUtf8.convert(bytes));
    } catch (_) {
      _invalidFrames++;
      return;
    }
    if (decoded is! Map<String, Object?>) {
      _invalidFrames++;
      return;
    }
    _onDecodedFrame(decoded);
  }

  void _onDecodedFrame(Map<String, Object?> value) {
    if (value['type'] == 'rpc_chunk') {
      _onChunk(value);
      return;
    }
    if (_chunks != null) {
      // An interrupted sequence is discarded, never emitted or replayed.
      _chunks = null;
      _invalidFrames++;
    }
    if (value['type'] == 'ready' && !_ready.isCompleted) {
      _ready.complete();
    }
    _onFrame(value);
  }

  void _onChunk(Map<String, Object?> chunk) {
    final chunkId = chunk['chunkId'];
    final index = chunk['index'];
    final count = chunk['count'];
    final byteLength = chunk['byteLength'];
    final data = chunk['data'];

    if (chunkId is! String ||
        chunkId.isEmpty ||
        chunkId.length > _maxChunkIdLength ||
        !_isSafeInt(index) ||
        !_isSafeInt(count) ||
        !_isSafeInt(byteLength)) {
      _rejectChunk();
      return;
    }
    final i = index! as int;
    final c = count! as int;
    final length = byteLength! as int;
    if (i < 0 ||
        c < 2 ||
        c > _maxChunkCount ||
        i >= c ||
        length < ompMaxFrameBytes ||
        length > ompMaxReassembledBytes) {
      _rejectChunk();
      return;
    }
    if (data is! String || !_isCanonicalBase64(data)) {
      _rejectChunk();
      return;
    }

    Uint8List bytes;
    try {
      bytes = base64.decode(data);
    } catch (_) {
      _rejectChunk();
      return;
    }
    if (bytes.length > _rpcChunkPayloadBytes) {
      _rejectChunk();
      return;
    }

    var pending = _chunks;
    if (pending == null) {
      if (i != 0) {
        _rejectChunk();
        return;
      }
      pending = _ChunkAssembly(
        chunkId: chunkId,
        count: c,
        byteLength: length,
      );
      _chunks = pending;
    } else if (pending.chunkId != chunkId ||
        pending.count != c ||
        pending.byteLength != length ||
        pending.nextIndex != i) {
      _rejectChunk();
      return;
    }

    pending.chunks.add(bytes);
    pending.receivedBytes += bytes.length;
    pending.nextIndex++;
    if (pending.receivedBytes > pending.byteLength) {
      _rejectChunk();
      return;
    }
    if (pending.nextIndex < pending.count) return;
    if (pending.receivedBytes != pending.byteLength) {
      _rejectChunk();
      return;
    }

    _chunks = null;
    final builder = BytesBuilder(copy: false);
    for (final part in pending.chunks) {
      builder.add(part);
    }
    Object? decoded;
    try {
      decoded = jsonDecode(_strictUtf8.convert(builder.takeBytes()));
    } catch (_) {
      _invalidFrames++;
      return;
    }
    if (decoded is! Map<String, Object?>) {
      _invalidFrames++;
      return;
    }
    _onFrame(decoded);
  }

  void _rejectChunk() {
    _chunks = null;
    _invalidFrames++;
  }

  void _onFrame(Map<String, Object?> frame) {
    if (!_framesController.isClosed) _framesController.add(frame);

    final id = frame['id'];
    if (frame['type'] != 'response' || id is! String) return;
    final pending = _pending[id];
    if (pending == null) return;

    // A frame that fails any envelope check is not authoritative: leave the
    // request pending so timeout/exit decides, and mark it unknown.
    if (frame['command'] != pending.type || frame['success'] is! bool) return;

    _pending.remove(id);
    pending.timer?.cancel();

    if (frame['success'] == true) {
      final result = <String, Object?>{};
      final data = frame['data'];
      if (data is Map<String, Object?>) result.addAll(data);
      result.addAll(frame);
      result['requestId'] = id;
      if (!pending.completer.isCompleted) pending.completer.complete(result);
      return;
    }

    if (!pending.completer.isCompleted) {
      pending.completer.completeError(OmpRpcException(
        type: pending.type,
        code: _safeCode(frame['code']) ?? 'rpc_error',
        delivery: OmpRpcDelivery.rejected,
        message: 'OMP rejected the command',
        requestId: id,
      ));
    }
  }

  void _onStdoutDone() {
    if (_lineBuffer.isNotEmpty || _discardingLine) _invalidFrames++;
    _lineBuffer = <int>[];
    _stdoutDone = true;
    _completeReadyError('stream_closed', 'OMP stdout closed before ready');
    if (_pending.isNotEmpty) {
      _failAll(
        _exitCode != null ? 'process_exit' : 'stream_closed',
        _exitCode != null
            ? 'OMP process exited before a response arrived'
            : 'OMP stdout closed before a response arrived',
      );
    }
    _maybeCloseFrames();
  }

  void _onExit(int code) {
    _exitCode = code;
    _closed = true;
    _completeReadyError('process_exit', 'OMP process exited before ready');
    // Buffered stdout may still contain terminal responses: settle pending
    // requests when stdout drains (or during close cleanup), not here.
    _maybeCloseFrames();
  }

  void _onStdinDone(Object? error) {
    if (error == null) return;
    if (_pending.isNotEmpty) {
      _failAll('stdin_error', 'OMP stdin failed before a response arrived');
    }
  }

  void _completeReadyError(String code, String message) {
    if (_ready.isCompleted) return;
    _ready.completeError(OmpRpcException(
      type: 'transport',
      code: code,
      delivery: OmpRpcDelivery.definitelyNotSent,
      message: '$message ${_diagnostics()}',
    ));
  }

  void _failAll(String code, String message) {
    final entries = _pending.entries.toList();
    _pending.clear();
    for (final entry in entries) {
      _fail(entry.key, entry.value, code: code, message: message);
    }
  }

  void _fail(
    String id,
    _PendingRequest pending, {
    required String code,
    required String message,
  }) {
    if (pending.completer.isCompleted) return;
    pending.timer?.cancel();
    pending.completer.completeError(OmpRpcException(
      type: pending.type,
      code: code,
      delivery: pending.written
          ? OmpRpcDelivery.unknown
          : OmpRpcDelivery.definitelyNotSent,
      message: '$message ${_diagnostics()}',
      requestId: id,
    ));
  }

  /// Hands one logical frame to the child.
  ///
  /// Returns true when the whole frame was accepted by stdin. Frames that fit
  /// one v1 line are sent verbatim; larger frames require negotiated v2 and
  /// are split into canonical `rpc_chunk` lines.
  bool _writeFrame(Map<String, Object?> frame) {
    late final String json;
    late final Uint8List bytes;
    try {
      json = jsonEncode(frame);
      bytes = utf8.encode(json);
    } catch (_) {
      throw const _FrameWriteFailure(false);
    }
    final byteLength = bytes.length;
    if (byteLength == 0 || byteLength > ompMaxReassembledBytes) {
      throw const _FrameWriteFailure(false);
    }
    if (byteLength + 1 <= ompMaxFrameBytes) {
      try {
        _stdin.writeln(json);
      } catch (_) {
        throw const _FrameWriteFailure(false);
      }
      return true;
    }
    if (_protocolVersion != 2) {
      // v1 peers cannot reassemble chunks; nothing has been written.
      throw const _FrameWriteFailure(false);
    }

    final count =
        (byteLength + _rpcChunkPayloadBytes - 1) ~/ _rpcChunkPayloadBytes;
    if (count < 2 || count > _maxChunkCount) {
      throw const _FrameWriteFailure(false);
    }
    final chunkId = 'out_${++_nextChunkId}';
    var sentAny = false;
    for (var index = 0; index < count; index++) {
      final start = index * _rpcChunkPayloadBytes;
      final end = start + _rpcChunkPayloadBytes < byteLength
          ? start + _rpcChunkPayloadBytes
          : byteLength;
      final data = base64.encode(Uint8List.sublistView(bytes, start, end));
      final line = jsonEncode(<String, Object?>{
        'type': 'rpc_chunk',
        'chunkId': chunkId,
        'index': index,
        'count': count,
        'byteLength': byteLength,
        'data': data,
      });
      // Metadata and base64 are ASCII, so code units are UTF-8 bytes here.
      if (line.length + 1 > ompMaxFrameBytes) {
        throw _FrameWriteFailure(sentAny);
      }
      try {
        _stdin.writeln(line);
      } catch (_) {
        throw _FrameWriteFailure(sentAny);
      }
      sentAny = true;
    }
    return true;
  }

  Future<void> _closeChild() async {
    Timer? escalation;
    if (_exitCode == null) {
      escalation = Timer(_closeGrace, () {
        if (_exitCode == null) _killChild(force: false);
      });
    }
    // A blocked sink must not prevent kill escalation.
    try {
      await _stdin.close().timeout(_closeGrace);
    } catch (_) {
      // Shutdown proceeds even when the sink cannot drain.
    }
    try {
      await _process.exitCode.timeout(
        _closeGrace + _killGrace,
        onTimeout: () {
          _killChild(force: true);
          return _exitCode ?? -1;
        },
      );
    } catch (_) {
      // Kill escalation may race with exit; cleanup proceeds regardless.
    }
    escalation?.cancel();

    await _stdoutSub.cancel();
    await _stderrSub.cancel();
    _failAll('closed', 'Transport closed before a response arrived');
    if (!_framesController.isClosed) {
      await _framesController.close();
    }
  }

  void _killChild({required bool force}) {
    try {
      if (force) {
        _process.kill(ProcessSignal.sigkill);
      } else {
        _process.kill();
      }
    } on UnsupportedError {
      try {
        _process.kill();
      } catch (_) {
        // Process is already gone.
      }
    } catch (_) {
      // Process is already gone.
    }
  }

  void _maybeCloseFrames() {
    if (_stdoutDone && _exitCode != null && !_framesController.isClosed) {
      unawaited(_framesController.close());
    }
  }

  String _diagnostics() =>
      'exit=${_exitCode ?? 'running'}, stderrBytes=$_stderrBytes, '
      'stderrLines=$_stderrLines, invalidFrames=$_invalidFrames';

  static String _frameType(Map<String, Object?> frame) =>
      frame['type'] is String ? frame['type']! as String : 'transport';

  static String? _safeCode(Object? value) {
    if (value is! String || value.isEmpty || value.length > 64) return null;
    for (final unit in value.codeUnits) {
      final letter = (unit >= 0x41 && unit <= 0x5A) ||
          (unit >= 0x61 && unit <= 0x7A);
      final digit = unit >= 0x30 && unit <= 0x39;
      if (!letter &&
          !digit &&
          unit != 0x5F &&
          unit != 0x2E &&
          unit != 0x3A &&
          unit != 0x2D) {
        return null;
      }
    }
    return value;
  }

  static bool _isCanonicalBase64(String data) {
    final length = data.length;
    if (length == 0 || length % 4 != 0) return false;
    if (data.codeUnitAt(length - 1) != 0x3D) return true;
    if (data.codeUnitAt(length - 2) == 0x3D) {
      final value = _base64Value(data.codeUnitAt(length - 3));
      return value >= 0 && (value & 0x0F) == 0;
    }
    final value = _base64Value(data.codeUnitAt(length - 2));
    return value >= 0 && (value & 0x03) == 0;
  }

  static int _base64Value(int unit) {
    if (unit >= 0x41 && unit <= 0x5A) return unit - 0x41;
    if (unit >= 0x61 && unit <= 0x7A) return unit - 0x61 + 26;
    if (unit >= 0x30 && unit <= 0x39) return unit - 0x30 + 52;
    if (unit == 0x2B) return 62;
    if (unit == 0x2F) return 63;
    return -1;
  }

  static bool _isSafeInt(Object? value) =>
      value is int &&
      value >= -_maxSafeInteger &&
      value <= _maxSafeInteger;

  static bool _isAbsolute(String value) {
    if (!Platform.isWindows) return value.startsWith('/');
    if (value.length >= 3 &&
        _isDriveLetter(value.codeUnitAt(0)) &&
        value.codeUnitAt(1) == 0x3A &&
        (value.codeUnitAt(2) == 0x5C || value.codeUnitAt(2) == 0x2F)) {
      return true;
    }
    return value.startsWith(r'\\');
  }

  static bool _isDriveLetter(int unit) =>
      (unit >= 0x41 && unit <= 0x5A) || (unit >= 0x61 && unit <= 0x7A);
}
