// Classifier contract only: synthetic frames, no credentials, no provider
// error text and no customer data. Native OMP acceptance is not tested here.

import 'package:bot_workspace/runtime/omp_prompt_failure.dart';
import 'package:flutter_test/flutter_test.dart';

Map<String, Object?> _errorFrame(Object? error) => <String, Object?>{
      'type': 'prompt_result',
      'id': 'synthetic-request',
      'agentInvoked': true,
      'status': 'error',
      'sessionSettled': true,
      if (error != null) 'error': error,
    };

Map<String, Object?> _error(Object? code, Object? httpStatus) =>
    <String, Object?>{
      'message': 'synthetic failure',
      'retryable': false,
      if (code != null) 'code': code,
      if (httpStatus != null) 'httpStatus': httpStatus,
    };

void main() {
  group('classifyOmpPromptFailure', () {
    test('only native prompt_result with status error is classified', () {
      expect(
        classifyOmpPromptFailure(<String, Object?>{
          'type': 'response',
          'status': 'error',
          'error': _error(null, 401),
        }),
        isNull,
      );
      for (final status in <Object?>[null, 'completed', 'aborted', 'error ']) {
        expect(
          classifyOmpPromptFailure(<String, Object?>{
            'type': 'prompt_result',
            'status': status,
            'error': _error(null, 401),
          }),
          isNull,
          reason: 'status=$status',
        );
      }
      expect(
        classifyOmpPromptFailure(<String, Object?>{
          'type': 'prompt_result',
          'error': _error(null, 401),
        }),
        isNull,
      );
    });

    test('explicit generic error defaults to provider', () {
      expect(
        classifyOmpPromptFailure(_errorFrame(_error(null, null))),
        OmpPromptFailure.provider,
      );
      expect(
        classifyOmpPromptFailure(_errorFrame(null)),
        OmpPromptFailure.provider,
      );
      expect(
        classifyOmpPromptFailure(_errorFrame('not a structured error')),
        OmpPromptFailure.provider,
      );
    });

    test('numeric 401 is authentication', () {
      expect(
        classifyOmpPromptFailure(_errorFrame(_error(null, 401))),
        OmpPromptFailure.authentication,
      );
    });

    test('403 stays provider without a stable invalid-key marker', () {
      expect(
        classifyOmpPromptFailure(_errorFrame(_error(null, 403))),
        OmpPromptFailure.provider,
      );
    });

    test('exact cost_cap code is costCap and outranks status hints', () {
      expect(
        classifyOmpPromptFailure(_errorFrame(_error('cost_cap', null))),
        OmpPromptFailure.costCap,
      );
      expect(
        classifyOmpPromptFailure(_errorFrame(_error('cost_cap', 401))),
        OmpPromptFailure.costCap,
      );
    });

    test('malformed evidence never produces authentication', () {
      for (final bad in <Object?>['401', 401.0, '403', true, <String>['401']]) {
        expect(
          classifyOmpPromptFailure(_errorFrame(_error(null, bad))),
          isNot(OmpPromptFailure.authentication),
          reason: 'httpStatus=$bad',
        );
      }
      for (final badCode in <Object?>[
        'Cost_cap',
        'cost_cap ',
        'authentication',
        401,
      ]) {
        expect(
          classifyOmpPromptFailure(_errorFrame(_error(badCode, null))),
          isNot(OmpPromptFailure.authentication),
          reason: 'code=$badCode',
        );
      }
      expect(
        classifyOmpPromptFailure(_errorFrame(<String, Object?>{
          'message': 'synthetic text mentioning 401 and authentication',
          'retryable': false,
        })),
        OmpPromptFailure.provider,
      );
      expect(
        classifyOmpPromptFailure(_errorFrame(<String, Object?>{
          'payload': <String, Object?>{
            'error': <String, Object?>{'httpStatus': 401},
          },
        })),
        OmpPromptFailure.provider,
      );
    });
  });
}
