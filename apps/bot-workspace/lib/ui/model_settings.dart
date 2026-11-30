import 'package:flutter/material.dart';

const Color _fg = Color(0xFF20232B);
const Color _muted = Color(0xFF616772);
const Color _border = Color(0xFFD5D9DF);
const Color _surface = Color(0xFFF6F7F9);
const Color _accent = Color(0xFF405BC3);
const Color _accentTint = Color(0x1A405BC3);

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
    const titleStyle = TextStyle(
      fontSize: 20,
      height: 28 / 20,
      fontWeight: FontWeight.w600,
      color: _fg,
    );
    const purposeStyle = TextStyle(
      fontSize: 12,
      height: 18 / 12,
      color: _muted,
    );
    const bodyStyle = TextStyle(
      fontSize: 14,
      height: 22 / 14,
      color: _fg,
    );
    const subheadStyle = TextStyle(
      fontSize: 14,
      height: 22 / 14,
      fontWeight: FontWeight.w600,
      color: _fg,
    );
    const fieldBorder = OutlineInputBorder(
      borderRadius: BorderRadius.all(Radius.circular(8)),
    );
    final firstRun = widget.onCancel == null;

    return SafeArea(
      child: SingleChildScrollView(
        padding: const EdgeInsets.symmetric(horizontal: 24, vertical: 20),
        child: Center(
          child: ConstrainedBox(
            constraints: const BoxConstraints(maxWidth: 440),
            child: Form(
              key: _formKey,
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: [
                  _productMark(),
                  const SizedBox(height: 8),
                  Text(
                    firstRun ? '连接你的第一个模型' : '模型配置',
                    style: titleStyle,
                  ),
                  const SizedBox(height: 4),
                  Text(
                    firstRun
                        ? '连接后就能和主管聊天。所有 Bot 共用这次配置。'
                        : '所有 Bot 共用这次配置。',
                    style: purposeStyle,
                  ),
                  const SizedBox(height: 12),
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
                        _authChoice(
                          choiceKey: const Key('model-settings-auth-local-omp'),
                          surfaceKey: const Key(
                            'model-settings-auth-local-omp-surface',
                          ),
                          value: ModelAuthSource.localOmp,
                          title: '使用本机 OMP 配置',
                          subtitle: '读取本机 OMP 已有的认证配置，不需在此输入密钥。',
                          selected: _authSource == ModelAuthSource.localOmp,
                          titleStyle: bodyStyle,
                          subtitleStyle: purposeStyle,
                        ),
                        const SizedBox(height: 4),
                        _authChoice(
                          choiceKey: const Key('model-settings-auth-workspace'),
                          surfaceKey: const Key(
                            'model-settings-auth-workspace-surface',
                          ),
                          value: ModelAuthSource.workspace,
                          title: '为此应用配置',
                          subtitle: '单独为此应用配置认证，凭据来源不自动回退。',
                          selected: _authSource == ModelAuthSource.workspace,
                          titleStyle: bodyStyle,
                          subtitleStyle: purposeStyle,
                        ),
                      ],
                    ),
                  ),
                  const SizedBox(height: 12),
                  TextFormField(
                    key: const Key('model-settings-provider'),
                    controller: _providerController,
                    enabled: !_saving,
                    style: bodyStyle,
                    textInputAction: TextInputAction.next,
                    onChanged: (_) {
                      setState(() => _error = null);
                    },
                    decoration: const InputDecoration(
                      labelText: '模型服务提供方',
                      hintText: '填写所用服务的名称',
                      labelStyle: purposeStyle,
                      hintStyle: purposeStyle,
                      border: fieldBorder,
                    ),
                    validator: (value) => value == null || value.trim().isEmpty
                        ? '请填写模型服务提供方'
                        : null,
                  ),
                  const SizedBox(height: 8),
                  TextFormField(
                    key: const Key('model-settings-model'),
                    controller: _modelController,
                    enabled: !_saving,
                    style: bodyStyle,
                    textInputAction: TextInputAction.next,
                    onChanged: (_) => _clearError(),
                    decoration: const InputDecoration(
                      labelText: '模型名称',
                      hintText: '填写所用模型的名称',
                      labelStyle: purposeStyle,
                      hintStyle: purposeStyle,
                      border: fieldBorder,
                    ),
                    validator: (value) => value == null || value.trim().isEmpty
                        ? '请填写模型名称'
                        : null,
                  ),
                  if (_authSource == ModelAuthSource.workspace) ...[
                    const SizedBox(height: 8),
                    TextFormField(
                      key: const Key('model-settings-api-key'),
                      controller: _apiKeyController,
                      obscureText: _obscureKey,
                      obscuringCharacter: '•',
                      autocorrect: false,
                      enableSuggestions: false,
                      enabled: !_saving,
                      style: bodyStyle,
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
                        labelStyle: purposeStyle,
                        hintStyle: purposeStyle,
                        helperStyle: purposeStyle,
                        border: fieldBorder,
                        suffixIcon: IconButton(
                          key: const Key('model-settings-toggle-key-visibility'),
                          tooltip: _obscureKey ? '显示密钥' : '隐藏密钥',
                          icon: Icon(
                            _obscureKey ? Icons.visibility_off : Icons.visibility,
                            color: _muted,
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
                  const SizedBox(height: 12),
                  Material(
                    color: _surface,
                    shape: RoundedRectangleBorder(
                      borderRadius: BorderRadius.circular(12),
                      side: BorderSide(color: _border),
                    ),
                    clipBehavior: Clip.antiAlias,
                    child: Padding(
                      padding: const EdgeInsets.all(12),
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          const Text('隐私说明', style: subheadStyle),
                          const SizedBox(height: 8),
                          const Text(
                            '使用云模型时，处理请求所需的消息、附件或项目片段会发送给所选模型服务。'
                            '聊天记录、项目决定和交接记录默认保存在本机，不进行产品云同步。',
                            style: bodyStyle,
                          ),
                          CheckboxListTile(
                            key: const Key('model-settings-privacy-checkbox'),
                            value: _privacyAccepted,
                            activeColor: _accent,
                            dense: true,
                            minTileHeight: 0,
                            minVerticalPadding: 0,
                            onChanged: _saving
                                ? null
                                : (value) {
                                    setState(
                                      () => _privacyAccepted = value ?? false,
                                    );
                                    _clearError();
                                  },
                            contentPadding: EdgeInsets.zero,
                            title: const Text('我已了解并同意上述数据边界',
                                style: bodyStyle),
                            controlAffinity: ListTileControlAffinity.leading,
                          ),
                        ],
                      ),
                    ),
                  ),
                  if (_error != null) ...[
                    const SizedBox(height: 16),
                    Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        const Icon(Icons.error_outline,
                            size: 18, color: Color(0xFFB3261E)),
                        const SizedBox(width: 8),
                        Expanded(
                          child: Text(
                            _error!,
                            style: purposeStyle.copyWith(
                              color: const Color(0xFFB3261E),
                            ),
                          ),
                        ),
                      ],
                    ),
                  ],
                  const SizedBox(height: 12),
                  if (firstRun)
                    SizedBox(
                      width: double.infinity,
                      child: FilledButton(
                        key: const Key('model-settings-save'),
                        style: FilledButton.styleFrom(backgroundColor: _accent),
                        onPressed: _saving ? null : _submit,
                        child: Text(
                          _saving ? '正在保存…' : '保存配置',
                          style: bodyStyle.copyWith(color: Colors.white),
                        ),
                      ),
                    )
                  else
                    Row(
                      mainAxisAlignment: MainAxisAlignment.end,
                      children: [
                        TextButton(
                          key: const Key('model-settings-cancel'),
                          onPressed: _saving ? null : widget.onCancel,
                          child: const Text('取消', style: bodyStyle),
                        ),
                        const SizedBox(width: 12),
                        FilledButton(
                          key: const Key('model-settings-save'),
                          style: FilledButton.styleFrom(backgroundColor: _accent),
                          onPressed: _saving ? null : _submit,
                          child: Text(
                            _saving ? '正在保存…' : '保存配置',
                            style: bodyStyle.copyWith(color: Colors.white),
                          ),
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

  Widget _productMark() {
    return Align(
      alignment: Alignment.centerLeft,
      child: SizedBox.square(
        dimension: 24,
        child: DecoratedBox(
          decoration: BoxDecoration(
            color: _accentTint,
            borderRadius: BorderRadius.circular(8),
          ),
          child: const Icon(Icons.account_tree_outlined, size: 14, color: _accent),
        ),
      ),
    );
  }

  Widget _authChoice({
    required Key choiceKey,
    required Key surfaceKey,
    required ModelAuthSource value,
    required String title,
    required String subtitle,
    required bool selected,
    required TextStyle titleStyle,
    required TextStyle subtitleStyle,
  }) {
    // ListTile paints ink on its nearest Material; the colored surface must be
    // that Material itself, otherwise a decorative background hides the ink.
    return Material(
      key: surfaceKey,
      color: selected ? _accentTint : _surface,
      shape: RoundedRectangleBorder(
        borderRadius: BorderRadius.circular(12),
        side: BorderSide(color: selected ? _accent : _border),
      ),
      clipBehavior: Clip.antiAlias,
      child: RadioListTile<ModelAuthSource>(
        key: choiceKey,
        value: value,
        enabled: !_saving,
        dense: true,
        minTileHeight: 0,
        minVerticalPadding: 0,
        selected: selected,
        activeColor: _accent,
        contentPadding: const EdgeInsets.symmetric(horizontal: 12, vertical: 4),
        title: Text(title, style: titleStyle),
        subtitle: Text(subtitle, style: subtitleStyle),
      ),
    );
  }
}
