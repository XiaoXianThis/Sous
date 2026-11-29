import 'package:flutter/material.dart';

// C 稿（c-team.svg）基线色板：内嵌卡片为 warning 色 12% 底色、圆角 9、左侧圆点。
const Color _kFg = Color(0xFF20232B);
const Color _kMuted = Color(0xFF616772);
const Color _kAccent = Color(0xFF405BC3);
const Color _kWarning = Color(0xFFB07A17);
const Color _kWarningFill = Color.fromRGBO(176, 122, 23, 0.12);
const double _kMaxWidth = 460.0;

/// 聊天内的事项 / 交接卡：打开事项与引用事项是两个独立意图。
class ItemCard extends StatelessWidget {
  const ItemCard({
    super.key,
    required this.title,
    required this.summary,
    this.status,
    this.onOpen,
    this.onQuote,
  });

  final String title;
  final String summary;
  final String? status;
  final VoidCallback? onOpen;
  final VoidCallback? onQuote;

  static const Key cardKey = Key('item-card');
  static const Key openKey = Key('item-card-open');
  static const Key quoteKey = Key('item-card-quote');
  static const Key statusKey = Key('item-card-status');

  @override
  Widget build(BuildContext context) {
    return Material(
      type: MaterialType.transparency,
      child: Container(
        key: cardKey,
        constraints: const BoxConstraints(maxWidth: _kMaxWidth),
        decoration: BoxDecoration(
          color: _kWarningFill,
          borderRadius: const BorderRadius.all(Radius.circular(9)),
        ),
        child: InkWell(
          key: openKey,
          borderRadius: const BorderRadius.all(Radius.circular(9)),
          onTap: onOpen,
          child: Padding(
            padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 9),
            child: Row(
              children: <Widget>[
                const Icon(Icons.circle, size: 7, color: _kWarning),
                const SizedBox(width: 8),
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    mainAxisSize: MainAxisSize.min,
                    children: <Widget>[
                      Text(
                        title,
                        style: const TextStyle(
                          fontSize: 13,
                          fontWeight: FontWeight.w600,
                          color: _kFg,
                        ),
                      ),
                      const SizedBox(height: 2),
                      Text(
                        summary,
                        style: const TextStyle(fontSize: 12, color: _kMuted),
                      ),
                      if (status != null && status!.isNotEmpty) ...<Widget>[
                        const SizedBox(height: 2),
                        Text(
                          status!,
                          key: statusKey,
                          style: const TextStyle(fontSize: 11, color: _kMuted),
                        ),
                      ],
                    ],
                  ),
                ),
                if (onQuote != null) ...<Widget>[
                  const SizedBox(width: 4),
                  SizedBox(
                    width: 26,
                    height: 26,
                    child: IconButton(
                      key: quoteKey,
                      tooltip: '引用事项',
                      iconSize: 16,
                      padding: EdgeInsets.zero,
                      constraints: const BoxConstraints(),
                      onPressed: onQuote,
                      icon: const Icon(Icons.format_quote_outlined, color: _kMuted),
                    ),
                  ),
                ],
                const Icon(Icons.chevron_right, size: 16, color: _kMuted),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

/// 聊天内的业务确认卡：查看变更、核对应用进度、确认、取消是各自独立的动作，
/// 「查看变更」「核对应用进度」只用于检查，不触发确认，也不弹出模态框。
class ConfirmationCard extends StatelessWidget {
  const ConfirmationCard({
    super.key,
    required this.title,
    required this.summary,
    this.details = const [],
    this.status,
    this.confirmLabel = '确认',
    this.cancelLabel = '取消',
    this.onConfirm,
    this.onCancel,
    this.onInspect,
    this.onCheck,
    this.checkLabel = '核对应用进度',
  });

  final String title;
  final String summary;
  final List<String> details;
  final String? status;
  final String confirmLabel;
  final String cancelLabel;
  final VoidCallback? onConfirm;
  final VoidCallback? onCancel;
  final VoidCallback? onInspect;
  final VoidCallback? onCheck;
  final String checkLabel;

  static const Key cardKey = Key('confirmation-card');
  static const Key inspectKey = Key('confirmation-card-inspect');
  static const Key checkKey = Key('confirmation-card-check');
  static const Key confirmKey = Key('confirmation-card-confirm');
  static const Key cancelKey = Key('confirmation-card-cancel');
  static const Key statusKey = Key('confirmation-card-status');

  @override
  Widget build(BuildContext context) {
    return Container(
      key: cardKey,
      constraints: const BoxConstraints(maxWidth: _kMaxWidth),
      padding: const EdgeInsets.all(12),
      decoration: BoxDecoration(
        color: _kWarningFill,
        borderRadius: const BorderRadius.all(Radius.circular(9)),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        mainAxisSize: MainAxisSize.min,
        children: <Widget>[
          Row(
            children: <Widget>[
              const Icon(Icons.circle, size: 7, color: _kWarning),
              const SizedBox(width: 8),
              Expanded(
                child: Text(
                  title,
                  style: const TextStyle(
                    fontSize: 14,
                    fontWeight: FontWeight.w600,
                    color: _kFg,
                  ),
                ),
              ),
            ],
          ),
          const SizedBox(height: 6),
          Text(summary, style: const TextStyle(fontSize: 13, color: _kFg)),
          if (details.isNotEmpty) ...<Widget>[
            const SizedBox(height: 6),
            ...details.map(
              (String detail) => Padding(
                padding: const EdgeInsets.only(left: 15, top: 2),
                child: Row(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: <Widget>[
                    const Text('· ', style: TextStyle(fontSize: 12, color: _kMuted)),
                    Expanded(
                      child: Text(
                        detail,
                        style: const TextStyle(fontSize: 12, color: _kMuted),
                      ),
                    ),
                  ],
                ),
              ),
            ),
          ],
          if (status != null && status!.isNotEmpty) ...<Widget>[
            const SizedBox(height: 6),
            Text(
              status!,
              key: statusKey,
              style: const TextStyle(fontSize: 11, color: _kMuted),
            ),
          ],
          if (onInspect != null || onCheck != null || onCancel != null || onConfirm != null) ...<Widget>[
            const SizedBox(height: 10),
            Wrap(
              spacing: 8,
              runSpacing: 4,
              alignment: WrapAlignment.end,
              children: <Widget>[
                if (onInspect != null)
                  Tooltip(
                    message: '查看变更（不执行确认）',
                    child: TextButton.icon(
                      key: inspectKey,
                      onPressed: onInspect,
                      icon: const Icon(Icons.visibility_outlined, size: 15),
                      label: const Text('查看变更'),
                      style: TextButton.styleFrom(foregroundColor: _kAccent),
                    ),
                  ),
                if (onCheck != null)
                  Tooltip(
                    message: '$checkLabel（不执行确认）',
                    child: TextButton.icon(
                      key: checkKey,
                      onPressed: onCheck,
                      icon: const Icon(Icons.fact_check_outlined, size: 15),
                      label: Text(checkLabel),
                      style: TextButton.styleFrom(foregroundColor: _kAccent),
                    ),
                  ),
                if (onCancel != null)
                  TextButton(
                    key: cancelKey,
                    onPressed: onCancel,
                    child: Text(cancelLabel),
                  ),
                if (onConfirm != null)
                  FilledButton(
                    key: confirmKey,
                    onPressed: onConfirm,
                    style: FilledButton.styleFrom(backgroundColor: _kAccent),
                    child: Text(confirmLabel),
                  ),
              ],
            ),
          ],
        ],
      ),
    );
  }
}
