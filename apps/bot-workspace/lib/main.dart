import 'dart:convert';
import 'dart:io';

import 'package:crypto/crypto.dart';
import 'package:flutter/material.dart';
import 'package:path/path.dart' as path;
import 'package:path_provider/path_provider.dart';

import 'core/workspace_controller.dart';
import 'platform/bundled_runtime.dart';
import 'platform/desktop_lifecycle.dart';
import 'research/research_profile.dart';
import 'runtime/omp_credentials.dart';
import 'runtime/omp_runtime.dart';
import 'ui/model_settings.dart';
import 'ui/workspace.dart';

void main() {
  WidgetsFlutterBinding.ensureInitialized();
  runApp(const _DesktopApp());
}

class _DesktopApp extends StatefulWidget {
  const _DesktopApp();

  @override
  State<_DesktopApp> createState() => _DesktopAppState();
}

class _DesktopAppState extends State<_DesktopApp> {
  late final Future<_DesktopHost> _boot;

  @override
  void initState() {
    super.initState();
    _boot = _DesktopHost.open();
    installDesktopLifecycle(shutdown: () async {
      final _DesktopHost host;
      try {
        host = await _boot;
      } catch (_) {
        return;
      }
      await host.controller.close();
    });
  }

  @override
  Widget build(BuildContext context) {
    final colors = ColorScheme.fromSeed(seedColor: const Color(0xff405bc3))
        .copyWith(primary: const Color(0xff405bc3), surface: Colors.white);
    return MaterialApp(
      title: 'Bot 工作台',
      debugShowCheckedModeBanner: false,
      theme: ThemeData(
        colorScheme: colors,
        scaffoldBackgroundColor: colors.surface,
        dividerColor: const Color(0xffd5d9df),
        fontFamilyFallback: [
          if (Platform.isWindows) ...['Microsoft YaHei UI', 'Microsoft YaHei'],
          if (Platform.isMacOS) 'PingFang SC',
        ],
        useMaterial3: true,
      ),
      home: FutureBuilder<_DesktopHost>(
        future: _boot,
        builder: (context, snapshot) {
          if (snapshot.hasError) {
            return const Scaffold(
              body: Center(child: Text('无法打开本地工作台。请检查应用数据目录是否可访问。')),
            );
          }
          final host = snapshot.data;
          if (host == null) {
            return const Scaffold(
              body: Center(child: CircularProgressIndicator(semanticsLabel: '正在打开工作台')),
            );
          }
          return _Session(host: host);
        },
      ),
    );
  }
}

class _Session extends StatefulWidget {
  const _Session({required this.host});

  final _DesktopHost host;

  @override
  State<_Session> createState() => _SessionState();
}

class _SessionState extends State<_Session> {
  @override
  Widget build(BuildContext context) {
    final host = widget.host;
    if (host.configuration == null) {
      return Scaffold(
        body: ModelSettings(
          onSave: (provider, model, key, authSource) async {
            await host.configure(provider, model, key, authSource);
            if (mounted) setState(() {});
          },
        ),
      );
    }
    return Workspace(controller: host.controller, onSettings: _openSettings);
  }

  Future<void> _openSettings() => showDialog<void>(
    context: context,
    builder: (dialogContext) {
      final host = widget.host;
      final configuration = host.configuration!;
      return Dialog(
        constraints: const BoxConstraints(maxWidth: 560, maxHeight: 760),
        child: ModelSettings(
          provider: configuration.provider,
          model: configuration.model,
          authSource: configuration.authSource,
          workspaceCredentialConfigured: configuration.authSource == ModelAuthSource.workspace,
          onSave: (provider, model, key, authSource) async {
            await host.configure(provider, model, key, authSource);
            if (dialogContext.mounted) Navigator.of(dialogContext).pop();
          },
          onCancel: () => Navigator.of(dialogContext).pop(),
        ),
      );
    },
  );
}

class _ModelConfiguration {
  const _ModelConfiguration(this.provider, this.model, this.authSource);

  final String provider;
  final String model;
  final ModelAuthSource authSource;

  String get qualifiedModel => '$provider/$model';
  Map<String, Object> toJson() => {
    'provider': provider,
    'model': model,
    'authSource': authSource.name,
  };
}

class _DesktopHost {
  _DesktopHost(this._dataDirectory, this._configurationFile, this.configuration, this._profile);

  final Directory _dataDirectory;
  final File _configurationFile;
  final String _profile;
  late final _managed = ResearchProfile.open(_dataDirectory);

  _ModelConfiguration? configuration;
  late final WorkspaceController controller;

  static Future<_DesktopHost> open() async {
    final override = Platform.environment['BOT_WORKSPACE_DATA_DIR'];
    if (override != null && (!path.isAbsolute(override) ||
        (Platform.isWindows && path.rootPrefix(override).length < 2))) {
      throw const FormatException('BOT_WORKSPACE_DATA_DIR 必须是绝对路径。');
    }
    final directory = override == null
        ? await getApplicationSupportDirectory()
        : Directory(path.normalize(override));
    await directory.create(recursive: true);
    final file = File(path.join(directory.path, 'model.json'));
    final resolved = await directory.resolveSymbolicLinks();
    final namespace = sha256.convert(utf8.encode(
      Platform.isWindows ? resolved.toLowerCase() : resolved,
    )).toString().substring(0, 32);
    _ModelConfiguration? configuration;
    if (await file.exists()) {
      final settings = jsonDecode(await file.readAsString());
      if (settings case {'provider': final String provider, 'model': final String model,
          'authSource': final String source}) {
        final authSource = ModelAuthSource.values.where((mode) => mode.name == source).firstOrNull;
        if (authSource != null) configuration = _ModelConfiguration(provider, model, authSource);
      }
    }
    final host = _DesktopHost(Directory(resolved), file, configuration, 'bot-workspace-$namespace');
    host.controller = await WorkspaceController.open(directory, startRuntime: host._start);
    return host;
  }

  Future<void> configure(String provider, String model, String apiKey, ModelAuthSource authSource) async {
    final cleanedProvider = provider.trim().toLowerCase();
    final modelName = model.trim();
    final namePrefix = '$cleanedProvider/';
    final cleanedModel = modelName.startsWith(namePrefix)
        ? modelName.substring(namePrefix.length)
        : modelName;
    if (cleanedProvider.isEmpty || cleanedModel.isEmpty ||
        cleanedProvider.contains('/') ||
        cleanedProvider.codeUnits.any((character) => character <= 32) ||
        cleanedModel.codeUnits.any((character) => character <= 32)) {
      throw const FormatException('请填写有效的服务商和模型标识。');
    }
    final key = apiKey.trim();
    if (authSource == ModelAuthSource.workspace) {
      final existing = configuration;
      if (key.isEmpty && (existing?.provider != cleanedProvider ||
          existing?.authSource != ModelAuthSource.workspace)) {
        throw const FormatException('请填写该服务的 API 密钥。');
      }
    }
    if (authSource == ModelAuthSource.workspace && key.isNotEmpty) {
      try {
        await OmpCredentials.importApiKey(
          executable: bundledOmpExecutable(),
          provider: cleanedProvider,
          apiKey: key,
          profile: _profile,
          managedHome: (await _managed).managedHome,
        );
      } catch (_) {
        throw StateError('无法保存服务密钥。请检查服务提供方和 OMP 运行时。');
      }
    }
    final next = _ModelConfiguration(cleanedProvider, cleanedModel, authSource);
    final temp = File('${_configurationFile.path}.tmp');
    await temp.writeAsString(jsonEncode(next.toJson()), flush: true);
    await temp.rename(_configurationFile.path);
    configuration = next;
    await controller.reconnect();
  }

  Future<OmpRuntime> _start(RuntimeRequest request) async {
    final configured = configuration;
    if (configured == null) throw StateError('尚未配置模型。');
    if (request.team && request.researchTeam) {
      throw StateError('不能同时启用实施团队和只读研究团队。');
    }
    final executable = bundledOmpExecutable();
    final managed = configured.authSource == ModelAuthSource.workspace
        ? await _managed
        : null;
    final research = request.researchTeam && managed != null
        ? await _prepareResearch(managed, executable, configured, request)
        : null;
    if (request.researchTeam && research == null) {
      request.onResearchFallback?.call();
    }
    return OmpRuntime.start(
      executable: executable,
      workingDirectory: research?.workingDirectory ?? request.workingDirectory,
      sessionDirectory: request.sessionDirectory,
      sessionId: request.sessionId,
      model: configured.qualifiedModel,
      profile: managed == null ? null : _profile,
      managedHome: managed?.managedHome,
      configOverlay: research?.configOverlay,
      team: request.team,
      systemPrompt: request.researchTeam
          ? '${request.systemPrompt}\n\n${research?.systemPrompt ?? ResearchProfile.fallbackPrompt}'
          : request.systemPrompt,
      tools: request.researchTeam ? research?.tools ?? const [] : request.tools,
      businessTools: request.researchTeam
          ? request.businessTools
                .where(
                  (tool) =>
                      tool.name == 'workspace_read_project' ||
                      tool.name == 'workspace_stop_work',
                )
                .toList()
          : request.businessTools,
    );
  }

  Future<ResearchLaunch?> _prepareResearch(
    ResearchProfile managed,
    String executable,
    _ModelConfiguration configured,
    RuntimeRequest request,
  ) async {
    try {
      await managed.verifyRuntime(executable);
      return await managed.prepareResearch(
        profile: _profile,
        model: configured.qualifiedModel,
        sessionKey: request.sessionKey,
      );
    } on ResearchProfileException {
      return null;
    } on FileSystemException {
      return null;
    }
  }
}
