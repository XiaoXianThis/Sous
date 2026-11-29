// Test-only fake OMP child for adapter contract regressions.
//
// It speaks just enough of the adapter's NDJSON RPC to drive deterministic
// frames. It is NOT an OMP implementation: it proves nothing about native OMP
// acceptance, never reads credentials, and never touches a real project.
// The test compiles this to a native executable and launches it as the child.

import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

const int _fixtureChunkBytes = 256 * 1024;
const int _fixtureLargeBlobBytes = 1200 * 1024;

String _option(List<String> args, String name) {
  for (final arg in args) {
    if (arg.startsWith('$name=')) return arg.substring(name.length + 1);
  }
  return '';
}

String _join(String directory, String name) {
  if (directory.endsWith('/') || directory.endsWith('\\')) {
    return '$directory$name';
  }
  return '$directory/${name.replaceAll('\\', '/')}';
}

/// Replace `@id` placeholders with the id of the frame being handled so a
/// static script can correlate emitted events to a dynamic request id.
Object? _expand(Object? value, String requestId) {
  if (value is String) return value == '@id' ? requestId : value;
  if (value is Map) {
    return <String, Object?>{
      for (final entry in value.entries)
        '${entry.key}': _expand(entry.value, requestId),
    };
  }
  if (value is List) {
    return <Object?>[for (final item in value) _expand(item, requestId)];
  }
  return value;
}

Future<void> main(List<String> argv) async {
  // Launched with workingDirectory as cwd and an empty environment. Script and
  // record live in that work directory; no production environment is injected.
  final work = Directory.current.path;
  final separator = work.endsWith('/') || work.endsWith('\\')
      ? ''
      : Platform.pathSeparator;
  final scriptPath = '$work${separator}fake_omp_script.json';
  final recordPath = '$work${separator}fake_omp_record.ndjson';

  Map<String, Object?> script;
  try {
    script = jsonDecode(File(scriptPath).readAsStringSync()) as Map<String, Object?>;
  } catch (_) {
    stderr.writeln('fake_omp: unreadable script');
    exit(64);
  }

  final records = File(recordPath).openWrite(mode: FileMode.append);
  void record(String phase, Object? value) {
    records.writeln(jsonEncode(<String, Object?>{'phase': phase, 'value': value}));
  }

  record('argv', argv);
  // Keys only, plus the four home paths the test itself created. Credential
  // values are never read, recorded or emitted.
  record('env', <String, Object?>{
    'keys': Platform.environment.keys.toList()..sort(),
    'home': Platform.environment['HOME'],
    'userprofile': Platform.environment['USERPROFILE'],
    'appdata': Platform.environment['APPDATA'],
    'localappdata': Platform.environment['LOCALAPPDATA'],
  });

  final sessionDirectory = _option(argv, '--session-dir');
  final resume = _option(argv, '--resume');
  final sessionFile = script['sessionFile'] as String? ??
      (resume.isNotEmpty
          ? resume
          : _join(sessionDirectory, 'fixture-session.json'));
  final file = File(sessionFile);
  if (!file.existsSync()) file.writeAsStringSync('{}\n');
  final sessionId = script['sessionId'] as String? ?? 'fixture-session-id';

  Map<String, Object?> dataFor(String type, Map<String, Object?> frame) {
    switch (type) {
      case 'negotiate_protocol':
        final echo = <String, Object?>{
          for (final entry in frame.entries)
            if (entry.key != 'type' && entry.key != 'id')
              entry.key: entry.value,
        };
        echo['protocolVersion'] = 2;
        return echo;
      case 'get_state':
        return <String, Object?>{
          'sessionFile': sessionFile,
          'sessionId': sessionId,
          'model': <String, Object?>{
            'provider': 'fixture',
            'id': 'fixture-model',
            'input': <Object?>['text', 'image'],
          },
        };
      case 'set_host_tools':
        final names = <String>[];
        final tools = frame['tools'];
        if (tools is List) {
          for (final tool in tools) {
            if (tool is Map && tool['name'] is String) {
              names.add(tool['name'] as String);
            }
          }
        }
        return <String, Object?>{'toolNames': names};
      case 'set_subagent_subscription':
        return <String, Object?>{'level': frame['level']};
      case 'get_messages_page':
        return <String, Object?>{
          'messages': <Object?>[],
          'hasMore': false,
        };
      default:
        return <String, Object?>{};
    }
  }

  var stdoutClosed = false;
  void write(Map<String, Object?> frame) {
    if (stdoutClosed) return;
    // A native terminal always reports a top-level status; never let a script
    // omission emit a prompt_result that looks like a false-positive frame.
    final outgoing = frame['type'] == 'prompt_result' && frame['status'] == null
        ? <String, Object?>{...frame, 'status': 'completed'}
        : frame;
    stdout.writeln(jsonEncode(outgoing));
  }

  Future<void> flushAll() async {
    if (!stdoutClosed) await stdout.flush();
    await records.flush();
  }

  var chunkCounter = 0;

  /// Mirror the transport's canonical v2 chunk framing for an oversized frame.
  void writeChunked(Map<String, Object?> frame) {
    final bytes = utf8.encode(jsonEncode(frame));
    final count =
        (bytes.length + _fixtureChunkBytes - 1) ~/ _fixtureChunkBytes;
    final chunkId = 'fixture_${++chunkCounter}';
    for (var index = 0; index < count; index++) {
      final start = index * _fixtureChunkBytes;
      final end = start + _fixtureChunkBytes < bytes.length
          ? start + _fixtureChunkBytes
          : bytes.length;
      write(<String, Object?>{
        'type': 'rpc_chunk',
        'chunkId': chunkId,
        'index': index,
        'count': count,
        'byteLength': bytes.length,
        'data': base64.encode(Uint8List.sublistView(bytes, start, end)),
      });
    }
  }

  String? pendingChunkId;
  var pendingChunkCount = 0;
  var pendingChunkLength = 0;
  var pendingChunkNext = 0;
  final List<List<int>> pendingChunkParts = <List<int>>[];

  void resetChunks() {
    pendingChunkId = null;
    pendingChunkCount = 0;
    pendingChunkLength = 0;
    pendingChunkNext = 0;
    pendingChunkParts.clear();
  }

  Future<void> handle(Map<String, Object?> frame) async {
    record('in', frame);
    final type = frame['type'];

    if (type == script['exitOn']) {
      await flushAll();
      exit(17);
    }
    if (type == script['closeStdoutOn'] && !stdoutClosed) {
      await stdout.flush();
      await records.flush();
      await stdout.close();
      stdoutClosed = true;
      return;
    }

    final id = frame['id'];
    if (id is String &&
        type != 'extension_ui_response' &&
        type != 'host_tool_result') {
      write(<String, Object?>{
        'type': 'response',
        'id': id,
        'success': true,
        'command': type,
        'data': dataFor('$type', frame),
      });
    } else if (type == 'negotiate_protocol') {
      // A handshake sent as a bare notification still gets an echo.
      write(<String, Object?>{
        'type': 'negotiate_protocol',
        'protocolVersion': 2,
        'supportedProtocolVersions': <Object?>[2],
      });
    }

    final chunkOn = script['chunkOn'];
    final largeMarker = chunkOn is Map ? chunkOn[type] : null;
    if (largeMarker is String) {
      writeChunked(<String, Object?>{
        'type': 'contract_large',
        'marker': largeMarker,
        'blob': 'Z' * _fixtureLargeBlobBytes,
      });
    }

    final onCommand = script['onCommand'];
    if (onCommand is Map) {
      final templates = onCommand[type];
      if (templates is List) {
        for (final template in templates) {
          if (template is Map) {
            write(_expand(template, id is String ? id : '') as Map<String, Object?>);
          }
        }
      }
    }
    await flushAll();
  }

  Future<void> consumeChunk(Map<String, Object?> frame) async {
    final chunkId = frame['chunkId'];
    final index = frame['index'];
    final count = frame['count'];
    final length = frame['byteLength'];
    final data = frame['data'];
    if (chunkId is! String ||
        index is! int ||
        count is! int ||
        length is! int ||
        data is! String ||
        count < 2) {
      resetChunks();
      return;
    }
    if (pendingChunkId == null) {
      if (index != 0) {
        resetChunks();
        return;
      }
      pendingChunkId = chunkId;
      pendingChunkCount = count;
      pendingChunkLength = length;
    } else if (pendingChunkId != chunkId ||
        pendingChunkCount != count ||
        pendingChunkLength != length ||
        pendingChunkNext != index) {
      resetChunks();
      if (index != 0) return;
      pendingChunkId = chunkId;
      pendingChunkCount = count;
      pendingChunkLength = length;
    }

    List<int> bytes;
    try {
      bytes = base64.decode(data);
    } catch (_) {
      resetChunks();
      return;
    }
    pendingChunkParts.add(bytes);
    pendingChunkNext++;
    if (pendingChunkNext < pendingChunkCount) return;
    if (length < pendingChunkParts.fold<int>(
        0, (total, part) => total + part.length)) {
      resetChunks();
      return;
    }
    final combined = Uint8List(length);
    var offset = 0;
    for (final part in pendingChunkParts) {
      combined.setRange(offset, offset + part.length, part);
      offset += part.length;
    }
    resetChunks();
    Object? decoded;
    try {
      decoded = jsonDecode(utf8.decode(combined));
    } catch (_) {
      return;
    }
    if (decoded is Map) {
      await handle(Map<String, Object?>.from(decoded));
    }
  }

  write(<String, Object?>{
    'type': 'ready',
    'protocolVersion': 1,
    'supportedProtocolVersions': <Object?>[1, 2],
  });
  final startup = script['startupFrames'];
  if (startup is List) {
    for (final template in startup) {
      if (template is Map) {
        write(Map<String, Object?>.from(template));
      }
    }
  }
  await flushAll();

  await for (final line
      in stdin.transform(utf8.decoder).transform(const LineSplitter())) {
    if (line.trim().isEmpty) continue;
    Object? decoded;
    try {
      decoded = jsonDecode(line);
    } catch (_) {
      continue;
    }
    if (decoded is! Map) continue;
    final frame = Map<String, Object?>.from(decoded);
    if (frame['type'] == 'rpc_chunk') {
      record('chunk', frame);
      await consumeChunk(frame);
      await records.flush();
      continue;
    }
    await handle(frame);
  }

  await flushAll();
  exit(0);
}
