import 'package:bot_workspace/ui/model_settings.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

Future<void> _tap(WidgetTester tester, Finder finder) async {
  await tester.ensureVisible(finder);
  await tester.pumpAndSettle();
  await tester.tap(finder);
  await tester.pumpAndSettle();
}

Future<void> _enterText(WidgetTester tester, Finder finder, String text) async {
  await tester.ensureVisible(finder);
  await tester.pumpAndSettle();
  await tester.enterText(finder, text);
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('ModelSettings starts with no auth choice; local OMP path sends an empty key',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final saves = <Map<String, dynamic>>[];

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            onSave: (provider, model, apiKey, authSource) async {
              saves.add(<String, dynamic>{
                'provider': provider,
                'model': model,
                'key': apiKey,
                'source': authSource,
              });
            },
          ),
        ),
      ),
    );

    expect(find.byKey(const Key('model-settings-cancel')), findsNothing);
    expect(find.byKey(const Key('model-settings-save')), findsOneWidget);
    expect(find.text('连接你的第一个模型'), findsOneWidget);
    expect(find.text('连接后就能和主管聊天。所有 Bot 共用这次配置。'), findsOneWidget);

    expect(
      find.text('单独为此应用配置认证，凭据来源不自动回退。'),
      findsOneWidget,
    );
    expect(find.byKey(const Key('model-settings-api-key')), findsNothing);

    await _enterText(
      tester,
      find.byKey(const Key('model-settings-provider')),
      '  acme  ',
    );
    await _enterText(
      tester,
      find.byKey(const Key('model-settings-model')),
      '  fast-model  ',
    );
    await _tap(tester, find.byKey(const Key('model-settings-privacy-checkbox')));
    await _tap(tester, find.byKey(const Key('model-settings-save')));

    expect(saves, isEmpty);
    expect(find.text('请选择凭据来源。'), findsOneWidget);

    await _tap(tester, find.byKey(const Key('model-settings-auth-local-omp')));
    expect(find.byKey(const Key('model-settings-api-key')), findsNothing);

    await _tap(tester, find.byKey(const Key('model-settings-save')));
    expect(saves, <Map<String, dynamic>>[
      <String, dynamic>{
        'provider': 'acme',
        'model': 'fast-model',
        'key': '',
        'source': ModelAuthSource.localOmp,
      },
    ]);
  });

  testWidgets('ModelSettings with a saved workspace credential allows a blank key only for the same provider',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final saves = <Map<String, dynamic>>[];

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            provider: 'acme',
            model: 'saved-model',
            authSource: ModelAuthSource.workspace,
            workspaceCredentialConfigured: true,
            onSave: (provider, model, apiKey, authSource) async {
              saves.add(<String, dynamic>{
                'provider': provider,
                'model': model,
                'key': apiKey,
                'source': authSource,
              });
            },
          ),
        ),
      ),
    );

    expect(find.text('留空表示沿用此应用已保存的密钥'), findsOneWidget);
    expect(
      tester.widget<TextFormField>(
        find.byKey(const Key('model-settings-api-key')),
      ).controller!.text,
      isEmpty,
    );

    await _tap(tester, find.byKey(const Key('model-settings-privacy-checkbox')));
    await _tap(tester, find.byKey(const Key('model-settings-save')));
    expect(saves, <Map<String, dynamic>>[
      <String, dynamic>{
        'provider': 'acme',
        'model': 'saved-model',
        'key': '',
        'source': ModelAuthSource.workspace,
      },
    ]);

    // Changing away from the saved provider invalidates the reusable key.
    await _enterText(
      tester,
      find.byKey(const Key('model-settings-provider')),
      'other-provider',
    );
    await _tap(tester, find.byKey(const Key('model-settings-save')));
    expect(saves, hasLength(1));
    expect(
      find.text('请填写 API 密钥；已有专用凭据且提供方未变时可留空'),
      findsOneWidget,
    );
  });

  testWidgets('ModelSettings dedicated credentials require a key until one is supplied',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    final saves = <Map<String, dynamic>>[];

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            provider: 'fresh-provider',
            model: 'fresh-model',
            authSource: ModelAuthSource.workspace,
            workspaceCredentialConfigured: false,
            onSave: (provider, model, apiKey, authSource) async {
              saves.add(<String, dynamic>{
                'provider': provider,
                'model': model,
                'key': apiKey,
                'source': authSource,
              });
            },
          ),
        ),
      ),
    );

    expect(find.text('请输入此应用使用的 API 密钥'), findsOneWidget);
    await _tap(tester, find.byKey(const Key('model-settings-privacy-checkbox')));
    await _tap(tester, find.byKey(const Key('model-settings-save')));

    expect(saves, isEmpty);
    expect(
      find.text('请填写 API 密钥；已有专用凭据且提供方未变时可留空'),
      findsOneWidget,
    );

    await _enterText(
      tester,
      find.byKey(const Key('model-settings-api-key')),
      'sk-workspace',
    );
    await _tap(tester, find.byKey(const Key('model-settings-save')));
    expect(saves, <Map<String, dynamic>>[
      <String, dynamic>{
        'provider': 'fresh-provider',
        'model': 'fresh-model',
        'key': 'sk-workspace',
        'source': ModelAuthSource.workspace,
      },
    ]);
  });

  testWidgets('ModelSettings keeps entered values when save fails and cancel is reported',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));
    var cancels = 0;

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            provider: 'one',
            model: 'two',
            authSource: ModelAuthSource.localOmp,
            onSave: (provider, model, apiKey, authSource) async {
              throw StateError('服务不可达');
            },
            onCancel: () => cancels++,
          ),
        ),
      ),
    );

    await _tap(tester, find.byKey(const Key('model-settings-privacy-checkbox')));
    await _tap(tester, find.byKey(const Key('model-settings-save')));

    expect(find.textContaining('保存失败：'), findsOneWidget);
    expect(find.textContaining('服务不可达'), findsOneWidget);
    expect(
      tester.widget<TextFormField>(
        find.byKey(const Key('model-settings-provider')),
      ).controller!.text,
      'one',
    );

    await _tap(tester, find.byKey(const Key('model-settings-cancel')));
    expect(cancels, 1);
  });

  testWidgets('ModelSettings lays out without overflow at 800x628', (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            onSave: (provider, model, apiKey, authSource) async {},
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();
    await tester.ensureVisible(find.byKey(const Key('model-settings-save')));
    await tester.pumpAndSettle();

    await _tap(tester, find.byKey(const Key('model-settings-auth-workspace')));
    await tester.ensureVisible(find.byKey(const Key('model-settings-save')));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
  });

  testWidgets('ModelSettings lays out without overflow on a widescreen window',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(1440, 900));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            provider: 'acme',
            model: 'saved-model',
            authSource: ModelAuthSource.workspace,
            workspaceCredentialConfigured: true,
            onSave: (provider, model, apiKey, authSource) async {},
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
  });

  testWidgets('ModelSettings first-run hides cancel; edit branch keeps prefill and cancel',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            onSave: (provider, model, apiKey, authSource) async {},
          ),
        ),
      ),
    );
    expect(find.byKey(const Key('model-settings-cancel')), findsNothing);
    expect(find.text('使用本机 OMP 配置'), findsOneWidget);
    expect(find.text('为此应用配置'), findsOneWidget);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            key: const Key('model-settings-edit-branch'),
            provider: 'kept-provider',
            model: 'kept-model',
            authSource: ModelAuthSource.localOmp,
            onCancel: () {},
            onSave: (provider, model, apiKey, authSource) async {},
          ),
        ),
      ),
    );
    expect(find.byKey(const Key('model-settings-cancel')), findsOneWidget);
    expect(
      tester.widget<TextFormField>(
        find.byKey(const Key('model-settings-provider')),
      ).controller!.text,
      'kept-provider',
    );
    expect(
      tester.widget<TextFormField>(
        find.byKey(const Key('model-settings-model')),
      ).controller!.text,
      'kept-model',
    );
    expect(
      tester.widget<Material>(
        find.byKey(const Key('model-settings-auth-local-omp-surface')),
      ).color,
      const Color(0x1A405BC3),
    );
    expect(
      tester.widget<Material>(
        find.byKey(const Key('model-settings-auth-workspace-surface')),
      ).color,
      const Color(0xFFF6F7F9),
    );
  });

  testWidgets('ModelSettings first-run save CTA and data boundary fit 800x628 without scroll',
      (tester) async {
    await tester.binding.setSurfaceSize(const Size(800, 628));
    addTearDown(() => tester.binding.setSurfaceSize(null));

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: ModelSettings(
            onSave: (provider, model, apiKey, authSource) async {},
          ),
        ),
      ),
    );
    await tester.pumpAndSettle();

    final save = tester.getRect(find.byKey(const Key('model-settings-save')));
    expect(save.top, greaterThanOrEqualTo(0));
    expect(save.bottom, lessThanOrEqualTo(628));
    expect(save.left, greaterThanOrEqualTo(0));
    expect(save.right, lessThanOrEqualTo(800));

    final boundary = tester.getRect(find.text('隐私说明'));
    expect(boundary.bottom, lessThanOrEqualTo(628));
    final consent = tester.getRect(
      find.byKey(const Key('model-settings-privacy-checkbox')),
    );
    expect(consent.bottom, lessThanOrEqualTo(628));
  });
}
