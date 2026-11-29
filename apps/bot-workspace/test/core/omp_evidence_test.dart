import 'package:bot_workspace/core/omp_evidence.dart';
import 'package:flutter_test/flutter_test.dart';

// Structural fixtures below describe the *shape* of pinned upstream RPC
// frames (cd6154cc). They are not captured runtime evidence and do not prove
// that any command, delegation or delivery actually happened.

Map<String, Object?> _row({
  required String id,
  Object? parent,
  Object? description,
  Object? task,
  Object? assignment,
  Object? status,
  Object? progress,
}) =>
    <String, Object?>{
      'id': id,
      if (parent != null) 'parentToolCallId': parent,
      if (description != null) 'description': description,
      if (task != null) 'task': task,
      if (assignment != null) 'assignment': assignment,
      if (status != null) 'status': status,
      if (progress != null) 'progress': progress,
    };

Map<String, Object?> _message(String role, Object? content, {String? stopReason}) =>
    <String, Object?>{
      'role': role,
      if (content != null) 'content': content,
      if (stopReason != null) 'stopReason': stopReason,
    };

List<Object?> _textBlocks(List<String> texts) => <Object?>[
      for (final text in texts)
        <String, Object?>{'type': 'text', 'text': text},
    ];

Map<String, Object?> _bashEnd({
  Object? result,
  Object? isError,
  Object? toolName,
  Object? toolCallId,
}) =>
    <String, Object?>{
      'type': 'tool_execution_end',
      'toolName': toolName ?? 'bash',
      'toolCallId': toolCallId ?? 'call-1',
      if (isError != null) 'isError': isError,
      if (result != null) 'result': result,
    };

Map<String, Object?> _bashResult(String text, {Object? details, Object? isError}) =>
    <String, Object?>{
      'content': _textBlocks(<String>[text]),
      if (details != null) 'details': details,
      if (isError != null) 'isError': isError,
    };

Map<String, Object?> _readEnd({
  Object? result,
  Object? isError,
  Object? toolName,
}) =>
    <String, Object?>{
      'type': 'tool_execution_end',
      'toolName': toolName ?? 'read',
      'toolCallId': 'call-read',
      if (isError != null) 'isError': isError,
      if (result != null) 'result': result,
    };

Map<String, Object?> _readResult(
  String text, {
  Object? display,
  Object? details,
  Object? isError,
}) =>
    <String, Object?>{
      'content': _textBlocks(<String>[text]),
      'details': details ??
          <String, Object?>{
            'resolvedPath': 'F:/work/a.txt',
            'fileSize': 12,
            'rowPrefixes': false,
            if (display != null) 'displayContent': display,
          },
      if (isError != null) 'isError': isError,
    };

Map<String, Object?> _display(String text, [Object? startLine = 1]) =>
    <String, Object?>{
      'text': text,
      'startLine': startLine ?? 1,
    };

void main() {
  group('parseTaskSnapshot', () {
    test('maps only structured get_subagents fields', () {
      final rows = parseTaskSnapshot(<String, Object?>{
        'subagents': <Object?>[
          _row(id: 'call-9', description: '父任务', status: 'completed'),
          _row(
            id: 'agent-2',
            parent: 'call-9',
            description: '界面检查',
            assignment: '检查布局',
            status: 'running',
            progress: <String, Object?>{'status': 'completed'},
          ),
          _row(id: 'agent-1', task: '派工', status: 'completed'),
        ],
      });

      expect(rows, hasLength(3));
      expect(rows.first.id, 'call-9');
      expect(rows[1].id, 'agent-2');
      expect(rows[1].parentId, 'call-9');
      expect(rows[1].parentUnresolved, isFalse);
      expect(rows[1].title, '界面检查');
      expect(rows[1].phase, 'running');
      expect(rows[1].detail, '检查布局');
      expect(rows[2].parentId, isNull);
      expect(rows[2].title, '派工');
      expect(rows[2].detail, isNull);
    });

    test('does not invent ancestry or status from absent fields', () {
      final rows = parseTaskSnapshot(<String, Object?>{
        'subagents': <Object?>[
          _row(id: 'a', status: 'pending'),
          _row(id: 'b', parent: 'call-unknown', status: ''),
          _row(id: 'c', parent: 'c', progress: <String, Object?>{'status': 'aborted'}),
          _row(id: ''),
          'not a row',
        ],
      });

      expect(rows.map((row) => row.parentId), <Object?>[null, null, null]);
      expect(rows[1].parentToolCallId, 'call-unknown');
      expect(rows[1].parentUnresolved, isTrue);
      expect(rows.map((row) => row.phase),
          <String>['pending', ompUnknownPhase, 'aborted']);
      expect(rows.map((row) => row.title), <String>['', '', '']);
    });

    test('ignores a missing or malformed subagents container', () {
      expect(parseTaskSnapshot(<String, Object?>{}), isEmpty);
      expect(
        parseTaskSnapshot(<String, Object?>{'subagents': <String, Object?>{}}),
        isEmpty,
      );
    });
  });

  group('parseTaskEvent', () {
    test('maps a lifecycle start with its upstream running status', () {
      final evidence = parseTaskEvent(<String, Object?>{
        'type': 'subagent_lifecycle',
        'payload': <String, Object?>{
          'id': 'agent-a',
          'index': 0,
          'agent': 'worker',
          'description': '组长 A',
          'status': 'started',
          'parentToolCallId': 'call-parent',
          'sessionFile': 'C:/sessions/a.jsonl',
        },
      });

      expect(evidence!.id, 'agent-a');
      expect(evidence.phase, 'running');
      expect(evidence.title, '组长 A');
      expect(evidence.parentId, isNull);
      expect(evidence.parentToolCallId, 'call-parent');
      expect(evidence.parentUnresolved, isTrue);
      expect(evidence.sessionFile, 'C:/sessions/a.jsonl');
    });

    test('falls back to name and keeps raw progress status', () {
      final evidence = parseTaskEvent(<String, Object?>{
        'type': 'subagent_lifecycle',
        'payload': <String, Object?>{
          'id': 'agent-b',
          'agent': 'reviewer',
          'description': '',
          'status': 'failed',
        },
      });

      expect(evidence!.title, 'reviewer');
      expect(evidence.phase, 'failed');
      expect(evidence.parentUnresolved, isFalse);
    });

    test('reads progress id, status and detail from the nested progress', () {
      final evidence = parseTaskEvent(<String, Object?>{
        'type': 'subagent_progress',
        'payload': <String, Object?>{
          'index': 1,
          'agent': 'worker',
          'task': '检查布局',
          'assignment': '只做只读核对',
          'progress': <String, Object?>{
            'id': 'agent-c',
            'description': '任务 C',
            'status': 'running',
          },
        },
      });

      expect(evidence!.id, 'agent-c');
      expect(evidence.title, '任务 C');
      expect(evidence.phase, 'running');
      expect(evidence.detail, '只做只读核对');
    });

    test('subagent_event retains a nested spawn tool call without a guessed tree', () {
      final evidence = parseTaskEvent(<String, Object?>{
        'type': 'subagent_event',
        'payload': <String, Object?>{
          'id': 'agent-parent',
          'event': <String, Object?>{
            'type': 'tool_execution_start',
            'toolName': 'task',
            'toolCallId': 'call-spawn',
            'args': <String, Object?>{'task': '子任务'},
          },
        },
      });

      expect(evidence!.id, 'agent-parent');
      expect(evidence.phase, ompUnknownPhase);
      expect(evidence.title, isEmpty);
      expect(evidence.parentId, isNull);
      expect(evidence.nestedEventType, 'tool_execution_start');
      expect(evidence.nestedToolName, 'task');
      expect(evidence.nestedToolCallId, 'call-spawn');

      final unrelated = parseTaskEvent(<String, Object?>{
        'type': 'subagent_event',
        'payload': <String, Object?>{
          'id': 'agent-parent',
          'event': <String, Object?>{'type': 'message_start'},
        },
      });
      expect(unrelated!.nestedToolCallId, isNull);
    });

    test('ignores unknown frames, missing payload and missing id', () {
      expect(parseTaskEvent(<String, Object?>{'type': 'message_end'}), isNull);
      expect(
        parseTaskEvent(<String, Object?>{'type': 'subagent_lifecycle'}),
        isNull,
      );
      expect(
        parseTaskEvent(<String, Object?>{
          'type': 'subagent_progress',
          'payload': <String, Object?>{},
        }),
        isNull,
      );
    });
  });

  group('parseMessageEvidence', () {
    test('reads a stamped assistant start without claiming completion', () {
      final evidence = parseMessageEvidence(
        'message_start',
        <String, Object?>{
          'messageId': 'msg-7',
          'message': _message('assistant', _textBlocks(<String>[])),
        },
      );

      expect(evidence, isNotNull);
      expect(evidence!.id, 'msg-7');
      expect(evidence.text, isEmpty);
      expect(evidence.ended, isFalse);
      expect(evidence.interrupted, isFalse);
    });

    test('uses the delta projection for text increments', () {
      final evidence = parseMessageEvidence(
        'message_update',
        <String, Object?>{
          'messageId': 'msg-7',
          'message': _message('assistant', null),
          'assistantMessageEvent': <String, Object?>{
            'type': 'text_delta',
            'contentIndex': 0,
            'delta': '正在输入',
          },
        },
      );

      expect(evidence!.text, '正在输入');
      expect(evidence.isDelta, isTrue);
      expect(evidence.ended, isFalse);
      expect(evidence.interrupted, isFalse);
    });

    test('prefers the accumulated full snapshot over a delta', () {
      final evidence = parseMessageEvidence(
        'message_update',
        <String, Object?>{
          'messageId': 'msg-7',
          'message': _message('assistant', _textBlocks(<String>['全文快照'])),
          'assistantMessageEvent': <String, Object?>{
            'type': 'text_delta',
            'contentIndex': 0,
            'delta': '增',
          },
        },
      );

      expect(evidence!.text, '全文快照');
      expect(evidence.isDelta, isFalse);
    });

    test('reads a text_end block from the delta projection', () {
      final evidence = parseMessageEvidence(
        'message_update',
        <String, Object?>{
          'messageId': 'msg-8',
          'message': _message('assistant', null),
          'assistantMessageEvent': <String, Object?>{
            'type': 'text_end',
            'contentIndex': 0,
            'content': '段落结束',
          },
        },
      );

      expect(evidence!.text, '段落结束');
      expect(evidence.isDelta, isFalse);
      expect(evidence.ended, isFalse);
    });

    test('marks interruption from explicit error or stopReason only', () {
      final aborted = parseMessageEvidence(
        'message_update',
        <String, Object?>{
          'messageId': 'msg-9',
          'message': _message('assistant', null),
          'assistantMessageEvent': <String, Object?>{
            'type': 'error',
            'reason': 'aborted',
          },
        },
      );
      expect(aborted!.interrupted, isTrue);
      expect(aborted.ended, isFalse);

      final failed = parseMessageEvidence(
        'message_update',
        <String, Object?>{
          'messageId': 'msg-10',
          'message': _message('assistant', null),
          'assistantMessageEvent': <String, Object?>{
            'type': 'error',
            'reason': 'error',
          },
        },
      );
      expect(failed!.interrupted, isTrue);

      final clean = parseMessageEvidence(
        'message_end',
        <String, Object?>{
          'messageId': 'msg-11',
          'message': _message(
            'assistant',
            _textBlocks(<String>['aborted']),
            stopReason: 'stop',
          ),
        },
      );
      expect(clean!.interrupted, isFalse);
      expect(clean.text, 'aborted');
    });

    test('reads only assistant text blocks from the final snapshot', () {
      final evidence = parseMessageEvidence(
        'message_end',
        <String, Object?>{
          'messageId': 'msg-12',
          'message': _message(
            'assistant',
            <Object?>[
              <String, Object?>{'type': 'thinking', 'thinking': '内部推理'},
              <String, Object?>{'type': 'text', 'text': '第一段'},
              <String, Object?>{'type': 'toolCall', 'name': 'bash'},
              <String, Object?>{'type': 'text', 'text': '第二段'},
            ],
            stopReason: 'aborted',
          ),
        },
      );

      expect(evidence!.text, '第一段第二段');
      expect(evidence.ended, isTrue);
      expect(evidence.interrupted, isTrue);
    });

    test('accepts a caller id only when the frame has no stamp', () {
      final fallback = parseMessageEvidence(
        'message_end',
        <String, Object?>{
          'message': _message('assistant', _textBlocks(<String>['完成'])),
        },
        messageId: 'msg-correlated',
      );
      expect(fallback!.id, 'msg-correlated');

      final stamped = parseMessageEvidence(
        'message_end',
        <String, Object?>{
          'messageId': 'msg-stamped',
          'message': _message('assistant', _textBlocks(<String>[])),
        },
        messageId: 'msg-correlated',
      );
      expect(stamped!.id, 'msg-stamped');
    });

    test('ignores other roles, run-level frames and unidentifiable frames', () {
      for (final type in <String>[
        'agent_end',
        'agent_pause',
        'prompt_result',
        'tool_execution_end',
        'message_update',
      ]) {
        final data = <String, Object?>{
          'message': _message('user', _textBlocks(<String>['用户原话'])),
          'messageId': 'msg-u',
          'status': 'aborted',
        };
        expect(parseMessageEvidence(type, data), isNull, reason: type);
      }
      expect(
        parseMessageEvidence('message_end', <String, Object?>{
          'message': _message('assistant', _textBlocks(<String>[])),
        }),
        isNull,
      );
    });
  });

  group('parseToolVerification', () {
    test('accepts a terminal successful bash result and bounds its excerpt', () {
      final verification = parseToolVerification(
        'tool_execution_end',
        _bashEnd(result: _bashResult('构建完成')),
      );
      expect(verification, '构建完成');

      final long = parseToolVerification(
        'tool_execution_end',
        _bashEnd(result: _bashResult('x' * 500)),
      );
      expect(long!.runes.length, ompToolExcerptMaxRunes);
      expect(long.endsWith('…'), isTrue);

      final noisy = parseToolVerification(
        'tool_execution_end',
        _bashEnd(result: _bashResult('第一行\r\n第二行\t完成\u0001')),
      );
      expect(noisy, '第一行 第二行 完成');
    });

    test('accepts a completed background bash job', () {
      final verification = parseToolVerification(
        'tool_execution_end',
        _bashEnd(
          result: _bashResult('后台完成', details: <String, Object?>{
            'async': <String, Object?>{
              'state': 'completed',
              'jobId': 'bg_1',
              'type': 'bash',
            },
          }),
        ),
      );
      expect(verification, '后台完成');
    });

    test('accepts a terminal successful native read with a structured file window', () {
      final verification = parseToolVerification(
        'tool_execution_end',
        _readEnd(
          result: _readResult(
            '1:已写入',
            display: _display('已写入'),
          ),
        ),
      );
      expect(verification, '已写入');

      final long = parseToolVerification(
        'tool_execution_end',
        _readEnd(
          result: _readResult(
            '1:内容',
            display: _display('行' * 500),
          ),
        ),
      );
      expect(long!.runes.length, ompToolExcerptMaxRunes);
      expect(long.endsWith('…'), isTrue);

      final noisy = parseToolVerification(
        'tool_execution_end',
        _readEnd(
          result: _readResult(
            '1:文本',
            display: _display('第一行\r\n第二行\t完成'),
          ),
        ),
      );
      expect(noisy, '第一行 第二行 完成');
    });

    test('rejects read errors and notice-only results without present content', () {
      final cases = <Map<String, Object?>>[
        _readEnd(
          isError: true,
          result: _readResult('1:文本', display: _display('文本')),
        ),
        _readEnd(
          result: _readResult(
            '1:文本',
            display: _display('文本'),
            isError: true,
          ),
        ),
        _readEnd(
          result: _readResult(
            '1:文本',
            details: <String, Object?>{
              'resolvedPath': 'F:/work/a.txt',
              'isError': true,
              'displayContent': _display('文本'),
            },
          ),
        ),
        // Missing file / out-of-range notice: text exists, no file window.
        _readEnd(
          result: _readResult(
            'Line 99 is beyond end of file (2 lines total).',
            details: <String, Object?>{'resolvedPath': 'F:/work/a.txt'},
          ),
        ),
        _readEnd(
          result: _readResult('1:文本', display: _display('')),
        ),
        _readEnd(
          result: _readResult(
            '1:文本',
            details: <String, Object?>{
              'isDirectory': true,
              'displayContent': _display('文本'),
            },
          ),
        ),
        _readEnd(
          result: _readResult(
            '1:文本',
            details: <String, Object?>{
              'notes': <Object?>['Could not read F:/missing: not found'],
              'displayContent': _display('文本'),
            },
          ),
        ),
      ];
      for (final frame in cases) {
        expect(parseToolVerification('tool_execution_end', frame), isNull);
      }
    });

    test('read verification requires the native read tool name', () {
      expect(
        parseToolVerification(
          'tool_execution_end',
          _readEnd(
            toolName: 'Read',
            result: _readResult('1:文本', display: _display('文本')),
          ),
        ),
        isNull,
      );
      expect(
        parseToolVerification(
          'tool_execution_end',
          _readEnd(
            toolName: 'write',
            result: _readResult('1:文本', display: _display('文本')),
          ),
        ),
        isNull,
      );
    });

    test('rejects non-terminal, non-bash and unidentifiable frames', () {
      for (final type in <String>[
        'tool_execution_start',
        'tool_execution_update',
        'tool_stream_update',
        'response',
      ]) {
        expect(
          parseToolVerification(
            type,
            _bashEnd(result: _bashResult('执行过')),
          ),
          isNull,
          reason: type,
        );
      }
      expect(
        parseToolVerification(
          'tool_execution_end',
          _bashEnd(result: _bashResult('执行过'), toolName: 'Bash'),
        ),
        isNull,
      );
      expect(
        parseToolVerification(
          'tool_execution_end',
          _bashEnd(result: _bashResult('执行过'), toolCallId: ''),
        ),
        isNull,
      );
      expect(
        parseToolVerification('tool_execution_end', <String, Object?>{
          'toolName': 'bash',
          'toolCallId': 'call-1',
        }),
        isNull,
      );
    });

    test('rejects explicit errors, failed exits and unfinished jobs', () {
      final cases = <Map<String, Object?>>[
        _bashEnd(result: _bashResult('失败'), isError: true),
        _bashEnd(result: _bashResult('失败', isError: true)),
        _bashEnd(
          result: _bashResult('失败', details: <String, Object?>{
            'exitCode': 2,
          }),
        ),
        _bashEnd(
          result: _bashResult('失败', details: <String, Object?>{
            'cancelled': true,
          }),
        ),
        _bashEnd(
          result: _bashResult('失败', details: <String, Object?>{
            'timedOut': true,
          }),
        ),
        _bashEnd(
          result: _bashResult('仍在运行', details: <String, Object?>{
            'async': <String, Object?>{'state': 'running'},
          }),
        ),
      ];
      for (final frame in cases) {
        expect(parseToolVerification('tool_execution_end', frame), isNull);
      }
    });

    test('rejects missing or non-text terminal content', () {
      final cases = <Map<String, Object?>>[
        _bashEnd(),
        _bashEnd(result: <String, Object?>{}),
        _bashEnd(result: <String, Object?>{
          'content': <Object?>[
            <String, Object?>{'type': 'image', 'data': '...'},
          ],
        }),
        _bashEnd(result: <String, Object?>{
          'content': <Object?>[
            <String, Object?>{'type': 'text', 'text': '   '},
          ],
        }),
      ];
      for (final frame in cases) {
        expect(parseToolVerification('tool_execution_end', frame), isNull);
      }
    });
  });
}
