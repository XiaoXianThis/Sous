import 'package:flutter/material.dart';

/// 凭据来源必须显式选择；没有自动回退。
enum ModelAuthSource { localOmp, workspace }

/// 全局唯一的模型服务配置界面；首次启动与后续重新打开共用。
///
/// 只负责呈现与校验：保存后的导航、凭据落盘由调用方通过 [onSave] 完成。
class ModelSettings extends StatefulWidget {
  const ModelSettings({
    super.key,
    this.provider = '',
    this.model = '',
    this.authSource,
    this.workspaceCredentialConfigured = false,
    required this.onSave,
    this.onCancel,
  });

  /// 已有配置（不含密钥）。密钥始终从空白开始。
  final String provider;
  final String model;

  /// null 表示首次启动，必须由用户显式选择；重新打开设置时由宿主预填。
  final ModelAuthSource? authSource;

  /// 宿主是否已为上面保存的 provider 保存专用凭据。
  /// 只有此值为 true 且 provider 未改动时，专用凭据的密钥才允许留空。
  final bool workspaceCredentialConfigured;

  /// 保存成功返回；失败请抛出异常，界面会保留输入并显示错误。
  final Future<void> Function(
    String provider,
    String model,
    String apiKey,
    ModelAuthSource authSource,
  ) onSave;

  final VoidCallback? onCancel;

  @override
  State<ModelSettings> createState() => _ModelSettingsState();
}

class _ModelSettingsState extends State<ModelSettings> {
  final _formKey = GlobalKey<FormState>();
  static const String _keyRequiredMessage =
      '请填写 API 密钥；已有专用凭据且提供方未变时可留空';
  late final TextEditingController _providerController;
  late final TextEditingController _modelController;
  late final TextEditingController _apiKeyController;
  ModelAuthSource? _authSource;

  bool _obscureKey = true;
  bool _privacyAccepted = false;
  bool _saving = false;
  String? _error;

  @override
  void initState() {
    super.initState();
    _providerController = TextEditingController(text: widget.provider);
    _modelController = TextEditingController(text: widget.model);
    _authSource = widget.authSource;
    // 凭据永不预填：本机 OMP 方案不显示密钥；专用凭据仅在宿主确认已保存且提供方未变时可留空。
    _apiKeyController = TextEditingController();
  }

  @override
  void dispose() {
    _providerController.dispose();
    _modelController.dispose();
    _apiKeyController.dispose();
    super.dispose();
  }

  void _clearError() {
    if (_error == null) return;
    setState(() => _error = null);
  }

  bool get _workspaceKeyReusable {
    if (!widget.workspaceCredentialConfigured) return false;
    final savedProvider = widget.provider.trim().toLowerCase();
    return _providerController.text.trim().toLowerCase() == savedProvider;
  }

  Future<void> _submit() async {
    if (_saving) return;
    final source = _authSource;
    if (source == null) {
      setState(() => _error = '请选择凭据来源。');
      return;
    }
    if (!_privacyAccepted) {
      setState(() => _error = '请先阅读并勾选下方隐私说明。');
      return;
    }
    if (source == ModelAuthSource.workspace &&
        !_workspaceKeyReusable &&
        _apiKeyController.text.trim().isEmpty) {
      setState(() => _error = _keyRequiredMessage);
      return;
    }
    if (!_formKey.currentState!.validate()) return;

    setState(() {
      _saving = true;
      _error = null;
    });
    try {
      await widget.onSave(
        _providerController.text.trim(),
        _modelController.text.trim(),
        source == ModelAuthSource.localOmp
            ? ''
            : _apiKeyController.text.trim(),
        source,
      );
    } catch (error) {
      if (!mounted) return;
      setState(() {
        _saving = false;
        _error = '保存失败：${_describeError(error)}';
      });
      return;
    }
    if (!mounted) return;
    setState(() => _saving = false);
  }

  String _describeError(Object error) {
    final text = error.toString().trim();
    return text.isEmpty ? '请稍后重试。' : text;
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final muted = theme.textTheme.bodyMedium?.copyWith(
      color: theme.colorScheme.onSurfaceVariant,
    );

    return SafeArea(
      child: SingleChildScrollView(
        padding: const EdgeInsets.symmetric(horizontal: 24, vertical: 28),
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 560),
            child: Form(
              key: _formKey,
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  Text('模型配置', style: theme.textTheme.headlineSmall),
                  const SizedBox(height: 8),
                  Text(
                    '应用内只配置一次，主管、项目负责人和临时子代理共用；设岗时不再配置模型。',
                    style: muted,
                  ),
                  const SizedBox(height: 24),
                  RadioGroup<ModelAuthSource>(
                    key: const Key('model-settings-auth-group'),
                    groupValue: _authSource,
                    onChanged: (value) {
                      if (_saving) return;
                      setState(() => _authSource = value);
                      _clearError();
                    },
                    child: Column(
                      children: [
                        RadioListTile<ModelAuthSource>(
                          key: const Key('model-settings-auth-local-omp'),
                          value: ModelAuthSource.localOmp,
                          enabled: !_saving,
                          title: const Text('使用本机 OMP 配置'),
                          subtitle: const Text(
                            '读取本机 OMP 已有的认证配置，不需在此输入密钥。',
                          ),
                          contentPadding: EdgeInsets.zero,
                        ),
                        RadioListTile<ModelAuthSource>(
                          key: const Key('model-settings-auth-workspace'),
                          value: ModelAuthSource.workspace,
                          enabled: !_saving,
                          title: const Text('为此应用配置'),
                          subtitle: const Text(
                            '单独为此应用配置认证，凭据来源不自动回退。',
                          ),
                          contentPadding: EdgeInsets.zero,
                        ),
                      ],
                    ),
                  ),
                  Text('请明确选择凭据来源，不会自动回退。', style: muted),
                  const SizedBox(height: 16),
                  TextFormField(
                    key: const Key('model-settings-provider'),
                    controller: _providerController,
                    enabled: !_saving,
                    textInputAction: TextInputAction.next,
                    onChanged: (_) {
                      setState(() => _error = null);
                    },
                    decoration: const InputDecoration(
                      labelText: '模型服务提供方',
                      hintText: '填写所用服务的名称',
                      border: OutlineInputBorder(),
                    ),
                    validator: (value) => value == null || value.trim().isEmpty
                        ? '请填写模型服务提供方'
                        : null,
                  ),
                  const SizedBox(height: 16),
                  TextFormField(
                    key: const Key('model-settings-model'),
                    controller: _modelController,
                    enabled: !_saving,
                    textInputAction: TextInputAction.next,
                    onChanged: (_) => _clearError(),
                    decoration: const InputDecoration(
                      labelText: '模型名称',
                      hintText: '填写所用模型的名称',
                      border: OutlineInputBorder(),
                    ),
                    validator: (value) => value == null || value.trim().isEmpty
                        ? '请填写模型名称'
                        : null,
                  ),
                  if (_authSource == ModelAuthSource.workspace) ...[
                    const SizedBox(height: 16),
                    TextFormField(
                      key: const Key('model-settings-api-key'),
                      controller: _apiKeyController,
                      obscureText: _obscureKey,
                      obscuringCharacter: '•',
                      autocorrect: false,
                      enableSuggestions: false,
                      enabled: !_saving,
                      textInputAction: TextInputAction.done,
                      onChanged: (_) => _clearError(),
                      onFieldSubmitted: (_) => _submit(),
                      decoration: InputDecoration(
                        labelText: 'API 密钥',
                        hintText: _workspaceKeyReusable
                            ? '留空表示沿用此应用已保存的密钥'
                            : '请输入此应用使用的 API 密钥',
                        helperText: '手动填写时支持 openai、anthropic、google 的密钥；'
                            '留空仅在已有专用凭据且提供方未变时可用。',
                        border: const OutlineInputBorder(),
                        suffixIcon: IconButton(
                          key: const Key('model-settings-toggle-key-visibility'),
                          tooltip: _obscureKey ? '显示密钥' : '隐藏密钥',
                          icon: Icon(
                            _obscureKey ? Icons.visibility_off : Icons.visibility,
                          ),
                          onPressed: () =>
                              setState(() => _obscureKey = !_obscureKey),
                        ),
                      ),
                      validator: _workspaceKeyReusable
                          ? null
                          : (value) => value == null || value.trim().isEmpty
                              ? _keyRequiredMessage
                              : null,
                    ),
                  ],
                  const SizedBox(height: 24),
                  Container(
                    padding: const EdgeInsets.all(16),
                    decoration: BoxDecoration(
                      border: Border.all(color: theme.dividerColor),
                      borderRadius: BorderRadius.circular(12),
                    ),
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text('隐私说明', style: theme.textTheme.titleMedium),
                        const SizedBox(height: 8),
                        Text(
                          '使用云模型时，处理请求所需的消息、附件或项目片段会发送给所选模型服务。'
                          '聊天记录、项目决定和交接记录默认保存在本机，不进行产品云同步。',
                          style: muted,
                        ),
                        CheckboxListTile(
                          key: const Key('model-settings-privacy-checkbox'),
                          value: _privacyAccepted,
                          onChanged: _saving
                              ? null
                              : (value) {
                                  setState(
                                    () => _privacyAccepted = value ?? false,
                                  );
                                  _clearError();
                                },
                          contentPadding: EdgeInsets.zero,
                          title: const Text('我已了解并同意上述数据边界'),
                          controlAffinity: ListTileControlAffinity.leading,
                        ),
                      ],
                    ),
                  ),
                  if (_error != null) ...[
                    const SizedBox(height: 16),
                    Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Icon(Icons.error_outline,
                            size: 18, color: theme.colorScheme.error),
                        const SizedBox(width: 8),
                        Expanded(
                          child: Text(
                            _error!,
                            style: TextStyle(color: theme.colorScheme.error),
                          ),
                        ),
                      ],
                    ),
                  ],
                  const SizedBox(height: 24),
                  Row(
                    mainAxisAlignment: MainAxisAlignment.end,
                    children: [
                      if (widget.onCancel != null)
                        TextButton(
                          key: const Key('model-settings-cancel'),
                          onPressed: _saving ? null : widget.onCancel,
                          child: const Text('取消'),
                        ),
                      const SizedBox(width: 12),
                      FilledButton(
                        key: const Key('model-settings-save'),
                        onPressed: _saving ? null : _submit,
                        child: Text(_saving ? '正在保存…' : '保存配置'),
                      ),
                    ],
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}
