import 'package:flutter/material.dart';
import 'package:flutter/services.dart';

// C 稿（c-team.svg）基线色板。失败色 C 稿未给出，沿用 Material 红色以明确区分未送达。
const Color _kFg = Color(0xFF20232B);
const Color _kMuted = Color(0xFF616772);
const Color _kAccent = Color(0xFF405BC3);
const Color _kBubbleFill = Color.fromRGBO(32, 35, 43, 0.07);
// C 稿基调：正文 14/22/400，作者 15/22/600，元信息 12/18（height 为字号倍率）。
const double _kBodyHeight = 22 / 14;
const double _kAuthorHeight = 22 / 15;
const double _kMetaHeight = 18 / 12;

/// 单条私聊消息：身份由调用方持有，不在此处排序或重放。
class MessageTile extends StatefulWidget {
  const MessageTile({
    super.key,
    required this.text,
    required this.fromUser,
    required this.author,
    this.authorAvatar,
    this.showAuthor = true,
    this.status,
    this.onRetry,
    this.onQuote,
    this.onCopy,
    this.onDecision,
    this.attachments = const [],
    this.cards = const [],
  });

  final String text;
  final bool fromUser;
  final String author;
  /// 可选的Bot身份头像；为空时回退到原有的 Send 图标。
  final Widget? authorAvatar;

  /// 是否展示Bot身份行；用户消息始终不展示身份。
  final bool showAuthor;

  /// 仅作展示的状态标签；不据此推断投递结果，失败只由 [onRetry] 是否提供决定。
  final String? status;
  final VoidCallback? onRetry;
  final VoidCallback? onQuote;
  final VoidCallback? onCopy;
  final VoidCallback? onDecision;
  final List<Widget> attachments;
  final List<Widget> cards;

  static const Key bubbleKey = Key('message-tile-bubble');
  static const Key textKey = Key('message-tile-text');
  static const Key statusKey = Key('message-tile-status');
  static const Key retryKey = Key('message-tile-retry');
  static const Key copyKey = Key('message-tile-copy');
  static const Key quoteKey = Key('message-tile-quote');
  static const Key decisionKey = Key('message-tile-decision');
  static const Key minorActionsKey = Key('message-tile-minor-actions');

  @override
  State<MessageTile> createState() => _MessageTileState();
}

class _MessageTileState extends State<MessageTile> {
  bool _hovering = false;
  bool _actionsFocused = false;
  final FocusNode _actionsFocusNode = FocusNode(
    canRequestFocus: false,
    debugLabel: 'message tile minor actions',
  );

  @override
  void dispose() {
    _actionsFocusNode.dispose();
    super.dispose();
  }

  bool get _actionsVisible => _hovering || _actionsFocused;

  void _setHovering(bool hovering) {
    if (!mounted || hovering == _hovering) return;
    setState(() => _hovering = hovering);
  }

  void _handleActionsFocusChange(bool focused) {
    if (!mounted || focused == _actionsFocused) return;
    setState(() => _actionsFocused = focused);
  }

  void _copyWholeMessage() {
    if (widget.onCopy != null) {
      widget.onCopy!();
    } else {
      Clipboard.setData(ClipboardData(text: widget.text));
    }
  }

  Widget _contextMenu(BuildContext context, EditableTextState state) {
    return AdaptiveTextSelectionToolbar.buttonItems(
      anchors: state.contextMenuAnchors,
      buttonItems: <ContextMenuButtonItem>[
        ...state.contextMenuButtonItems,
        ContextMenuButtonItem(label: '复制整条消息', onPressed: _copyWholeMessage),
        if (widget.onQuote != null)
          ContextMenuButtonItem(label: '引用', onPressed: widget.onQuote),
        if (widget.onDecision != null)
          ContextMenuButtonItem(label: '标记为决定', onPressed: widget.onDecision),
        if (widget.onRetry != null)
          ContextMenuButtonItem(label: '重发', onPressed: widget.onRetry),
      ],
    );
  }

  Widget _iconAction({
    required Key key,
    required IconData icon,
    required String tooltip,
    required VoidCallback onPressed,
  }) {
    return SizedBox(
      width: 24,
      height: 24,
      child: IconButton(
        key: key,
        tooltip: tooltip,
        iconSize: 16,
        padding: EdgeInsets.zero,
        constraints: const BoxConstraints(),
        onPressed: onPressed,
        icon: Icon(icon, color: _kMuted),
      ),
    );
  }

  Widget _authorLine() {
    return Padding(
      padding: const EdgeInsets.only(bottom: 4),
      child: Row(
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          widget.authorAvatar ??
              const Icon(Icons.send_outlined, size: 14, color: _kAccent),
          const SizedBox(width: 4),
          Text(
            widget.author,
            style: const TextStyle(
              fontSize: 15,
              height: _kAuthorHeight,
              fontWeight: FontWeight.w600,
              color: _kFg,
            ),
          ),
        ],
      ),
    );
  }

  Widget _bubble() {
    return Container(
      key: MessageTile.bubbleKey,
      padding: widget.fromUser
          ? const EdgeInsets.symmetric(horizontal: 12, vertical: 8)
          : EdgeInsets.zero,
      decoration: widget.fromUser
          ? const BoxDecoration(
              color: _kBubbleFill,
              borderRadius: BorderRadius.all(Radius.circular(15)),
            )
          : null,
      child: Column(
        crossAxisAlignment:
            widget.fromUser ? CrossAxisAlignment.end : CrossAxisAlignment.start,
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          SelectableText(
            widget.text,
            key: MessageTile.textKey,
            contextMenuBuilder: _contextMenu,
            style: const TextStyle(
              fontSize: 14,
              height: _kBodyHeight,
              fontWeight: FontWeight.w400,
              color: _kFg,
            ),
          ),
          if (widget.status != null && widget.status!.isNotEmpty) ...<Widget>[
            const SizedBox(height: 4),
            Text(
              widget.status!,
              key: MessageTile.statusKey,
              style: const TextStyle(fontSize: 12, height: _kMetaHeight, color: _kMuted),
            ),
          ],
          if (widget.attachments.isNotEmpty) ...<Widget>[
            const SizedBox(height: 8),
            Wrap(
              spacing: 8,
              runSpacing: 8,
              children: widget.attachments
                  .map(
                    (Widget attachment) => ConstrainedBox(
                      constraints: const BoxConstraints(maxWidth: 220),
                      child: attachment,
                    ),
                  )
                  .toList(growable: false),
            ),
          ],
          for (final card in widget.cards)
            Padding(padding: const EdgeInsets.only(top: 8), child: card),
        ],
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final List<Widget> actions = <Widget>[
      if (widget.onCopy != null)
        _iconAction(
          key: MessageTile.copyKey,
          icon: Icons.copy_all_outlined,
          tooltip: '复制整条消息',
          onPressed: _copyWholeMessage,
        ),
      if (widget.onQuote != null)
        _iconAction(
          key: MessageTile.quoteKey,
          icon: Icons.format_quote_outlined,
          tooltip: '引用',
          onPressed: widget.onQuote!,
        ),
      if (widget.onDecision != null)
        _iconAction(
          key: MessageTile.decisionKey,
          icon: Icons.push_pin_outlined,
          tooltip: '标记为决定',
          onPressed: widget.onDecision!,
        ),
    ];

    return MouseRegion(
      onEnter: (_) => _setHovering(true),
      onExit: (_) => _setHovering(false),
      child: Padding(
        padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
        child: Row(
          mainAxisAlignment:
              widget.fromUser ? MainAxisAlignment.end : MainAxisAlignment.start,
          children: <Widget>[
            Flexible(
              child: Column(
                crossAxisAlignment: widget.fromUser
                    ? CrossAxisAlignment.end
                    : CrossAxisAlignment.start,
                mainAxisSize: MainAxisSize.min,
                children: <Widget>[
                  if (!widget.fromUser && widget.showAuthor) _authorLine(),
                  Row(
                    mainAxisSize: MainAxisSize.min,
                    crossAxisAlignment: CrossAxisAlignment.center,
                    children: <Widget>[
                      Flexible(
                        child: GestureDetector(
                          onTap: widget.onRetry,
                          child: _bubble(),
                        ),
                      ),
                      if (widget.onRetry != null) ...<Widget>[
                        const SizedBox(width: 8),
                        SizedBox(
                          width: 24,
                          height: 24,
                          child: IconButton(
                            key: MessageTile.retryKey,
                            tooltip: '重发',
                            iconSize: 18,
                            padding: EdgeInsets.zero,
                            constraints: const BoxConstraints(),
                            onPressed: widget.onRetry,
                            icon: const Icon(Icons.error, color: Colors.red),
                          ),
                        ),
                      ],
                    ],
                  ),
                  if (actions.isNotEmpty) ...<Widget>[
                    const SizedBox(height: 4),
                    SizedBox(
                      height: 24,
                      child: Focus(
                        focusNode: _actionsFocusNode,
                        onFocusChange: _handleActionsFocusChange,
                        child: Opacity(
                          key: MessageTile.minorActionsKey,
                          opacity: _actionsVisible ? 1 : 0,
                          alwaysIncludeSemantics: true,
                          child: IgnorePointer(
                            ignoring: !_actionsVisible,
                            child: Row(
                              mainAxisSize: MainAxisSize.min,
                              children: actions,
                            ),
                          ),
                        ),
                      ),
                    ),
                  ],
                ],
              ),
            ),
          ],
        ),
      ),
    );
  }
}
