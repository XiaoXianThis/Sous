import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

/// 发送前附在输入框上方的附件。[preview] 只在有截图或缩略图时提供；
/// [onPreview] 由宿主接管查看动作，未提供时使用组件内置预览。
class ComposerAttachment {
  const ComposerAttachment(this.id, this.name, {this.preview, this.onPreview});

  final String id;
  final String name;
  final Uint8List? preview;
  final VoidCallback? onPreview;
}

/// 私聊输入框。草稿、附件、引用和发送后的效果均由宿主持有，
/// 本组件只把用户意图通过回调交回宿主，不关心回复是否正在进行。
class Composer extends StatelessWidget {
  const Composer({
    super.key,
    required this.control,
    required this.focusNode,
    this.reference,
    this.attachments = const <ComposerAttachment>[],
    required this.onClearReference,
    required this.onRemoveAttachment,
    required this.onBrowse,
    required this.onPasteImage,
    required this.onSend,
  });

  final TextEditingController control;
  final FocusNode focusNode;
  final String? reference;
  final List<ComposerAttachment> attachments;
  final VoidCallback onClearReference;
  final ValueChanged<String> onRemoveAttachment;
  final VoidCallback onBrowse;
  final Future<bool> Function() onPasteImage;
  final VoidCallback onSend;

  bool get _hasContent =>
      control.text.trim().isNotEmpty || attachments.isNotEmpty;

  void _send() {
    // 输入法候选未确认时，Enter 属于输入法，不发送消息。
    if (!_hasContent || !control.value.composing.isCollapsed) return;
    onSend();
  }

  void _sendAndRefocus() {
    _send();
    // 点击发送后把焦点交还输入框，使下一次 Enter 仍可直接发送。
    focusNode.requestFocus();
  }

  KeyEventResult _handleKeyEvent(FocusNode node, KeyEvent event) {
    if (event is! KeyDownEvent || event.synthesized) {
      return KeyEventResult.ignored;
    }

    final keyboard = HardwareKeyboard.instance;
    final key = event.logicalKey;
    if (key == LogicalKeyboardKey.keyV &&
        !keyboard.isAltPressed &&
        (keyboard.isControlPressed || keyboard.isMetaPressed)) {
      // 宿主先取走剪贴板图片并自行加入附件；不吞掉按键，避免破坏原生文本粘贴。
      unawaited(onPasteImage());
      return KeyEventResult.ignored;
    }

    if (key != LogicalKeyboardKey.enter &&
        key != LogicalKeyboardKey.numpadEnter) {
      return KeyEventResult.ignored;
    }
    if (!control.value.composing.isCollapsed ||
        keyboard.isShiftPressed ||
        keyboard.isControlPressed ||
        keyboard.isMetaPressed ||
        keyboard.isAltPressed) {
      // Shift+Enter 交给原生多行输入；合成中的 Enter 交给输入法。
      return KeyEventResult.ignored;
    }
    _send();
    return KeyEventResult.handled;
  }

  void _previewAttachment(BuildContext context, ComposerAttachment attachment) {
    final bytes = attachment.preview;
    showDialog<void>(
      context: context,
      builder: (BuildContext context) {
        final theme = Theme.of(context);
        return Dialog(
          child: Padding(
            padding: const EdgeInsets.all(16),
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: <Widget>[
                Text(attachment.name, style: theme.textTheme.titleMedium),
                const SizedBox(height: 16),
                if (bytes != null)
                  ConstrainedBox(
                    constraints: const BoxConstraints(maxWidth: 640, maxHeight: 480),
                    child: Image.memory(bytes, fit: BoxFit.contain),
                  )
                else
                  const SizedBox(
                    width: 96,
                    height: 96,
                    child: Icon(Icons.insert_drive_file_outlined, size: 64),
                  ),
                const SizedBox(height: 16),
                Align(
                  alignment: Alignment.centerRight,
                  child: TextButton(
                    key: const Key('composer-preview-close'),
                    onPressed: () => Navigator.of(context).pop(),
                    child: const Text('关闭'),
                  ),
                ),
              ],
            ),
          ),
        );
      },
    );
  }

  Widget _attachmentTile(BuildContext context, ComposerAttachment attachment) {
    final theme = Theme.of(context);
    final bytes = attachment.preview;
    return Container(
      key: Key('composer-attachment-${attachment.id}'),
      decoration: BoxDecoration(
        color: theme.colorScheme.surfaceContainerHighest.withValues(alpha: 0.5),
        borderRadius: BorderRadius.circular(9),
        border: Border.all(
          color: theme.colorScheme.outline.withValues(alpha: 0.4),
        ),
      ),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          Tooltip(
            message: '查看附件',
            child: InkWell(
              key: Key('composer-preview-attachment-${attachment.id}'),
              onTap: () {
                final preview = attachment.onPreview;
                if (preview != null) {
                  preview();
                } else {
                  _previewAttachment(context, attachment);
                }
              },
              child: Padding(
                padding: const EdgeInsets.fromLTRB(8, 8, 4, 8),
                child: Row(
                  mainAxisSize: MainAxisSize.min,
                  children: <Widget>[
                    if (bytes != null)
                      ClipRRect(
                        borderRadius: BorderRadius.circular(5),
                        child: Image.memory(
                          bytes,
                          width: 32,
                          height: 32,
                          fit: BoxFit.cover,
                        ),
                      )
                    else
                      const SizedBox(
                        width: 32,
                        height: 32,
                        child: Icon(Icons.insert_drive_file_outlined, size: 20),
                      ),
                    const SizedBox(width: 8),
                    ConstrainedBox(
                      constraints: const BoxConstraints(maxWidth: 180),
                      child: Text(
                        attachment.name,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: theme.textTheme.bodySmall,
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ),
          IconButton(
            key: Key('composer-remove-attachment-${attachment.id}'),
            tooltip: '移除附件',
            icon: const Icon(Icons.close, size: 16),
            visualDensity: VisualDensity.compact,
            constraints: const BoxConstraints.tightFor(width: 32, height: 32),
            onPressed: () => onRemoveAttachment(attachment.id),
          ),
        ],
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final ref = reference;
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        if (ref != null || attachments.isNotEmpty)
          Padding(
            padding: const EdgeInsets.only(bottom: 8),
            child: ConstrainedBox(
              key: const Key('composer-attachments-view'),
              constraints: const BoxConstraints(maxHeight: 120),
              child: SingleChildScrollView(
                child: Wrap(
                  spacing: 8,
                  runSpacing: 8,
                  crossAxisAlignment: WrapCrossAlignment.center,
                  children: <Widget>[
                    if (ref != null)
                      InputChip(
                        key: const Key('composer-reference'),
                        avatar: const Icon(Icons.reply, size: 16),
                        label: ConstrainedBox(
                          constraints: const BoxConstraints(maxWidth: 240),
                          child: Text(
                            '引用：$ref',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                          ),
                        ),
                        onDeleted: onClearReference,
                        deleteButtonTooltipMessage: '取消引用',
                        visualDensity: VisualDensity.compact,
                      ),
                    for (final attachment in attachments)
                      _attachmentTile(context, attachment),
                  ],
                ),
              ),
            ),
          ),
        ValueListenableBuilder<TextEditingValue>(
          valueListenable: control,
          builder: (BuildContext context, TextEditingValue value, Widget? child) {
            final enabled = (value.text.trim().isNotEmpty ||
                    attachments.isNotEmpty) &&
                value.composing.isCollapsed;
            return Container(
              constraints: const BoxConstraints(minHeight: 44),
              decoration: BoxDecoration(
                borderRadius: BorderRadius.circular(14),
                border: Border.all(
                  color: theme.colorScheme.outline.withValues(alpha: 0.7),
                ),
              ),
              child: Row(
                crossAxisAlignment: CrossAxisAlignment.end,
                children: <Widget>[
                  IconButton(
                    key: const Key('composer-browse'),
                    tooltip: '添加附件',
                    icon: const Icon(Icons.add),
                    style: IconButton.styleFrom(
                      foregroundColor: theme.colorScheme.onSurfaceVariant,
                    ),
                    visualDensity: VisualDensity.compact,
                    padding: const EdgeInsets.all(8),
                    constraints: const BoxConstraints.tightFor(width: 40, height: 40),
                    onPressed: onBrowse,
                  ),
                  Expanded(
                    child: Focus(
                      canRequestFocus: false,
                      onKeyEvent: _handleKeyEvent,
                      child: TextField(
                        key: const Key('composer-input'),
                        controller: control,
                        focusNode: focusNode,
                        minLines: 1,
                        maxLines: 4,
                        keyboardType: TextInputType.multiline,
                        textInputAction: TextInputAction.newline,
                        decoration: const InputDecoration(
                          hintText: '发消息…',
                          border: InputBorder.none,
                          isDense: true,
                          contentPadding: EdgeInsets.symmetric(vertical: 8),
                        ),
                      ),
                    ),
                  ),
                  Padding(
                    padding: const EdgeInsets.all(4),
                    child: IconButton(
                      key: const Key('composer-send'),
                      tooltip: '发送',
                      icon: const Icon(Icons.arrow_upward),
                      style: IconButton.styleFrom(
                        backgroundColor: theme.colorScheme.primary,
                        foregroundColor: theme.colorScheme.onPrimary,
                        disabledBackgroundColor: theme.colorScheme.onSurface
                            .withValues(alpha: 0.08),
                        disabledForegroundColor: theme.colorScheme.onSurface
                            .withValues(alpha: 0.38),
                        shape: const CircleBorder(),
                        minimumSize: const Size(32, 32),
                        padding: const EdgeInsets.all(8),
                      ),
                      onPressed: enabled ? _sendAndRefocus : null,
                    ),
                  ),
                ],
              ),
            );
          },
        ),
      ],
    );
  }
}
