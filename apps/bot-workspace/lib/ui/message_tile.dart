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

/// 单条私聊消息：无状态叶节点，位置与身份由调用方持有，不在此处排序或重放。
class MessageTile extends StatelessWidget {
  const MessageTile({
    super.key,
    required this.text,
    required this.fromUser,
    required this.author,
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

  void _copyWholeMessage() {
    if (onCopy != null) {
      onCopy!();
    } else {
      Clipboard.setData(ClipboardData(text: text));
    }
  }

  Widget _contextMenu(BuildContext context, EditableTextState state) {
    return AdaptiveTextSelectionToolbar.buttonItems(
      anchors: state.contextMenuAnchors,
      buttonItems: <ContextMenuButtonItem>[
        ...state.contextMenuButtonItems,
        ContextMenuButtonItem(label: '复制整条消息', onPressed: _copyWholeMessage),
        if (onQuote != null)
          ContextMenuButtonItem(label: '引用', onPressed: onQuote),
        if (onDecision != null)
          ContextMenuButtonItem(label: '标记为决定', onPressed: onDecision),
        if (onRetry != null)
          ContextMenuButtonItem(label: '重发', onPressed: onRetry),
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
          const Icon(Icons.send_outlined, size: 14, color: _kAccent),
          const SizedBox(width: 4),
          Text(
            author,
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
      key: bubbleKey,
      padding: fromUser
          ? const EdgeInsets.symmetric(horizontal: 12, vertical: 8)
          : EdgeInsets.zero,
      decoration: fromUser
          ? const BoxDecoration(
              color: _kBubbleFill,
              borderRadius: BorderRadius.all(Radius.circular(15)),
            )
          : null,
      child: Column(
        crossAxisAlignment:
            fromUser ? CrossAxisAlignment.end : CrossAxisAlignment.start,
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          SelectableText(
            text,
            key: textKey,
            contextMenuBuilder: _contextMenu,
            style: const TextStyle(
              fontSize: 14,
              height: _kBodyHeight,
              fontWeight: FontWeight.w400,
              color: _kFg,
            ),
          ),
          if (status != null && status!.isNotEmpty) ...<Widget>[
            const SizedBox(height: 4),
            Text(
              status!,
              key: statusKey,
              style: const TextStyle(fontSize: 12, height: _kMetaHeight, color: _kMuted),
            ),
          ],
          if (attachments.isNotEmpty) ...<Widget>[
            const SizedBox(height: 8),
            Wrap(
              spacing: 8,
              runSpacing: 8,
              children: attachments
                  .map(
                    (Widget attachment) => ConstrainedBox(
                      constraints: const BoxConstraints(maxWidth: 220),
                      child: attachment,
                    ),
                  )
                  .toList(growable: false),
            ),
          ],
          if (cards.isNotEmpty) ...<Widget>[
            const SizedBox(height: 8),
            ...cards,
          ],
        ],
      ),
    );
  }

  @override
  Widget build(BuildContext context) {
    final List<Widget> actions = <Widget>[
      if (onCopy != null)
        _iconAction(
          key: copyKey,
          icon: Icons.copy_all_outlined,
          tooltip: '复制整条消息',
          onPressed: _copyWholeMessage,
        ),
      if (onQuote != null)
        _iconAction(
          key: quoteKey,
          icon: Icons.format_quote_outlined,
          tooltip: '引用',
          onPressed: onQuote!,
        ),
      if (onDecision != null)
        _iconAction(
          key: decisionKey,
          icon: Icons.push_pin_outlined,
          tooltip: '标记为决定',
          onPressed: onDecision!,
        ),
    ];

    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 8),
      child: Row(
        mainAxisAlignment:
            fromUser ? MainAxisAlignment.end : MainAxisAlignment.start,
        children: <Widget>[
          Flexible(
            child: Column(
              crossAxisAlignment: fromUser
                  ? CrossAxisAlignment.end
                  : CrossAxisAlignment.start,
              mainAxisSize: MainAxisSize.min,
              children: <Widget>[
                if (!fromUser) _authorLine(),
                Row(
                  mainAxisSize: MainAxisSize.min,
                  crossAxisAlignment: CrossAxisAlignment.center,
                  children: <Widget>[
                    Flexible(child: GestureDetector(onTap: onRetry, child: _bubble())),
                    if (onRetry != null) ...<Widget>[
                      const SizedBox(width: 8),
                      SizedBox(
                        width: 24,
                        height: 24,
                        child: IconButton(
                          key: retryKey,
                          tooltip: '重发',
                          iconSize: 18,
                          padding: EdgeInsets.zero,
                          constraints: const BoxConstraints(),
                          onPressed: onRetry,
                          icon: const Icon(Icons.error, color: Colors.red),
                        ),
                      ),
                    ],
                  ],
                ),
                if (actions.isNotEmpty) ...<Widget>[
                  const SizedBox(height: 4),
                  Row(
                    mainAxisSize: MainAxisSize.min,
                    children: actions,
                  ),
                ],
              ],
            ),
          ),
        ],
      ),
    );
  }
}
