// Delivery inspection surface for stage 3 (项目交付与首发).
//
// Sources:
//   * work/specs/bot-workspace/requirements.md §21 (line 21): 获准实施后团队在
//     独立副本中修改和验证，负责人回到原对话交付成果卡，写明改了什么、如何验证，
//     并提供差异供检查；用户确认应用后才写回项目。
//   * work/specs/bot-workspace/tasks.md, stage 3 (lines 14, 42): 交付列出新增/
//     修改/删除及验证证据；冲突不静默覆盖。
//   * Main 冻结决策：本界面只读。宿主在用户主动点击时用非确认对话框打开它，
//     「应用成果」只能来自原私聊中的确认卡，不能由查看差异触发。
//
// This file is presentation only: it imports no backend/core/runtime code and
// receives its data through stable constructor arguments. The [onDiff] future
// is invoked once per selection with the whole change (path + kind), and late
// results are discarded with a request token. Fast switching — including
// add/delete rows that share a path — can never show a stale diff or error.

import 'package:flutter/material.dart';

// Palette mirrors the tokens in work/assets/design/bot-workspace/c-team.svg.
const Color _fg = Color(0xFF20232B);
const Color _muted = Color(0xFF616772);
const Color _border = Color(0xFFD5D9DF);
const Color _surface = Color(0xFFF6F7F9);
const Color _accent = Color(0xFF405BC3);
const Color _success = Color(0xFF278357);
const Color _warning = Color(0xFFB07A17);
const Color _accentTint = Color(0x1A405BC3); // accent at ~10%

const List<String> _monoFallback = <String>['Consolas', 'Menlo', 'Courier New'];

/// One path reported by a delivery and how it changed.
///
/// A file↔directory replacement can produce two rows with the same [path] but
/// different [kind], so a row is identified by path + kind (or its index),
/// never by path alone.
///
/// [kind] is kept as a [String] so the host can pass its backend vocabulary
/// through verbatim. Common spellings (`added`/`a`/`new`, `deleted`/`d`/
/// `removed`, `changed`/`m`/`modified` and their Chinese labels) are
/// recognised; anything else is shown as a change.
@immutable
class DeliveryChangeView {
  const DeliveryChangeView({required this.path, required this.kind});

  final String path;
  final String kind;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      (other is DeliveryChangeView && other.path == path && other.kind == kind);

  @override
  int get hashCode => Object.hash(path, kind);
}

/// Read-only view of a delivery: changed/added/deleted paths, validation
/// evidence and the diff of the currently selected change (path + kind).
///
/// Opened by the host as a non-confirming dialog on a deliberate click. There
/// is no apply action anywhere in this widget: per requirements §21 and the
/// stage 3 decision, application only happens from the original in-chat
/// confirmation card, never from here.
class DeliveryReview extends StatefulWidget {
  const DeliveryReview({
    super.key,
    required this.title,
    required this.changes,
    required this.validation,
    required this.onDiff,
  });

  final String title;
  final List<DeliveryChangeView> changes;
  final List<String> validation;
  final Future<String> Function(DeliveryChangeView change) onDiff;

  @override
  State<DeliveryReview> createState() => _DeliveryReviewState();
}

class _DeliveryReviewState extends State<DeliveryReview> {
  int? _selectedIndex;
  String _diff = '';
  String? _error;
  bool _loading = false;
  int _request = 0;

  /// The selected row by index, not by path: add/delete rows may share a path.
  DeliveryChangeView? get _selectedChange {
    final index = _selectedIndex;
    final changes = widget.changes;
    if (index == null || index < 0 || index >= changes.length) return null;
    return changes[index];
  }

  @override
  void initState() {
    super.initState();
    if (widget.changes.isNotEmpty) {
      _selectedIndex = 0;
      _loading = true;
      _requestDiff(widget.changes.first, _request);
    }
  }

  @override
  void didUpdateWidget(covariant DeliveryReview oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.changes.isEmpty) {
      if (_selectedIndex != null) {
        _selectedIndex = null;
        _diff = '';
        _error = null;
        _loading = false;
        _request++;
      }
      return;
    }
    final index = _selectedIndex;
    final needsReselect = index == null ||
        index < 0 ||
        index >= widget.changes.length ||
        oldWidget.changes.length != widget.changes.length ||
        oldWidget.changes[index] != widget.changes[index];
    if (needsReselect) {
      _select(0);
    } else if (!identical(oldWidget.onDiff, widget.onDiff)) {
      _select(index);
    }
  }

  /// Select a row by index and start a fresh diff request for its change
  /// object. The monotonically increasing token is what makes rapid switching
  /// safe: results from an earlier row are ignored even if they finish later,
  /// and two rows sharing a path never get each other's diff.
  void _select(int index) {
    final token = ++_request;
    final change = widget.changes[index];
    setState(() {
      _selectedIndex = index;
      _diff = '';
      _error = null;
      _loading = true;
    });
    _requestDiff(change, token);
  }

  Future<void> _requestDiff(DeliveryChangeView change, int token) async {
    try {
      final diff = await widget.onDiff(change);
      if (!mounted || token != _request) return;
      setState(() {
        _loading = false;
        _error = null;
        _diff = diff;
      });
    } catch (error) {
      if (!mounted || token != _request) return;
      setState(() {
        _loading = false;
        _diff = '';
        _error = '差异加载失败：$error';
      });
    }
  }

  void _retry() {
    final index = _selectedIndex;
    if (index != null) _select(index);
  }

  @override
  Widget build(BuildContext context) {
    final changes = widget.changes;
    final validation = widget.validation;

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 16, 12, 10),
          child: Row(
            children: <Widget>[
              Expanded(
                child: Text(
                  widget.title,
                  style: const TextStyle(
                    fontSize: 16,
                    fontWeight: FontWeight.w600,
                    color: _fg,
                  ),
                ),
              ),
              IconButton(
                tooltip: '关闭',
                icon: const Icon(Icons.close, size: 20),
                color: _muted,
                focusColor: _accentTint,
                hoverColor: _accentTint,
                onPressed: () => Navigator.of(context).maybePop(),
              ),
            ],
          ),
        ),
        const Divider(height: 1, color: _border),
        Padding(
          padding: const EdgeInsets.fromLTRB(20, 14, 20, 20),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: <Widget>[
              _sectionTitle('变更 (${changes.length})'),
              const SizedBox(height: 6),
              ConstrainedBox(
                constraints: const BoxConstraints(maxHeight: 176),
                child: changes.isEmpty
                    ? const _EmptyHint('本次交付没有变更')
                    : ListView.builder(
                        shrinkWrap: true,
                        itemCount: changes.length,
                        itemBuilder: (context, index) =>
                            _changeTile(changes[index], index),
                      ),
              ),
              const SizedBox(height: 14),
              _sectionTitle('验证证据'),
              const SizedBox(height: 6),
              ConstrainedBox(
                constraints: const BoxConstraints(maxHeight: 116),
                child: validation.isEmpty
                    ? const _EmptyHint('未提供验证证据')
                    : ListView.builder(
                        shrinkWrap: true,
                        itemCount: validation.length,
                        itemBuilder: (context, index) =>
                            _validationRow(validation[index]),
                      ),
              ),
              const SizedBox(height: 14),
              _diffHeader(),
              const SizedBox(height: 6),
              Container(
                height: 248,
                decoration: BoxDecoration(
                  color: _surface,
                  border: Border.all(color: _border),
                  borderRadius: BorderRadius.circular(10),
                ),
                padding: const EdgeInsets.all(10),
                child: _diffBody(),
              ),
            ],
          ),
        ),
      ],
    );
  }

  Widget _changeTile(DeliveryChangeView change, int index) {
    final kind = _normalizeKind(change.kind);
    return ListTile(
      dense: true,
      selected: index == _selectedIndex,
      selectedTileColor: _accentTint,
      focusColor: _accentTint,
      hoverColor: _accentTint,
      leading: Icon(_kindIcon(kind), size: 20, color: _kindColor(kind)),
      title: Text(
        change.path,
        maxLines: 2,
        overflow: TextOverflow.ellipsis,
        style: const TextStyle(fontSize: 13, color: _fg),
      ),
      subtitle: Text(
        _kindLabel(kind),
        style: const TextStyle(fontSize: 11, color: _muted),
      ),
      onTap: () => _select(index),
    );
  }

  Widget _validationRow(String text) => Padding(
        padding: const EdgeInsets.symmetric(vertical: 4),
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: <Widget>[
            const Icon(Icons.check_circle_outline, size: 16, color: _success),
            const SizedBox(width: 8),
            Expanded(
              child: Text(
                text,
                style: const TextStyle(fontSize: 13, color: _fg),
              ),
            ),
          ],
        ),
      );

  Widget _diffHeader() {
    final selected = _selectedChange;
    final label = selected == null
        ? '未选择路径'
        : '${selected.path} · ${_kindLabel(_normalizeKind(selected.kind))}';
    return Row(
      children: <Widget>[
        const Text(
          '差异',
          style: TextStyle(
            fontSize: 14,
            fontWeight: FontWeight.w600,
            color: _fg,
          ),
        ),
        const SizedBox(width: 8),
        Expanded(
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: const TextStyle(
              fontSize: 12,
              color: _muted,
              fontFamily: 'monospace',
              fontFamilyFallback: _monoFallback,
            ),
          ),
        ),
        if (_loading)
          const SizedBox(
            width: 14,
            height: 14,
            child: CircularProgressIndicator(strokeWidth: 2, color: _accent),
          ),
      ],
    );
  }

  Widget _diffBody() {
    if (_loading) {
      return const Center(
        child: Text('加载差异…', style: TextStyle(fontSize: 13, color: _muted)),
      );
    }
    if (_error != null) {
      return Center(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: <Widget>[
            const Icon(Icons.error_outline, size: 22, color: _warning),
            const SizedBox(height: 6),
            Text(
              _error!,
              textAlign: TextAlign.center,
              style: const TextStyle(fontSize: 13, color: _fg),
            ),
            const SizedBox(height: 8),
            TextButton(
              style: ButtonStyle(
                overlayColor: WidgetStateProperty.resolveWith<Color?>(
                  (states) => states.contains(WidgetState.focused) ||
                          states.contains(WidgetState.hovered)
                      ? _accentTint
                      : null,
                ),
              ),
              onPressed: _retry,
              child: const Text(
                '重试',
                style: TextStyle(fontSize: 13, color: _accent),
              ),
            ),
          ],
        ),
      );
    }
    if (_diff.isEmpty) {
      return const Center(
        child: Text('无差异', style: TextStyle(fontSize: 13, color: _muted)),
      );
    }
    // Selectable and monospace: long lines scroll horizontally, diff bodies
    // scroll vertically, and the text can be copied by keyboard or mouse.
    return SingleChildScrollView(
      scrollDirection: Axis.horizontal,
      child: SingleChildScrollView(
        child: SelectableText(
          _diff,
          style: const TextStyle(
            fontSize: 13,
            height: 1.45,
            color: _fg,
            fontFamily: 'monospace',
            fontFamilyFallback: _monoFallback,
          ),
        ),
      ),
    );
  }

  static String _normalizeKind(String raw) {
    switch (raw.trim().toLowerCase()) {
      case 'added':
      case 'add':
      case 'a':
      case 'new':
      case 'created':
      case 'create':
      case '新增':
        return 'added';
      case 'deleted':
      case 'delete':
      case 'd':
      case 'removed':
      case 'remove':
      case '删除':
        return 'deleted';
      default:
        return 'changed';
    }
  }

  static IconData _kindIcon(String kind) {
    switch (kind) {
      case 'added':
        return Icons.add_circle_outline;
      case 'deleted':
        return Icons.remove_circle_outline;
      default:
        return Icons.edit_outlined;
    }
  }

  static String _kindLabel(String kind) {
    switch (kind) {
      case 'added':
        return '新增';
      case 'deleted':
        return '删除';
      default:
        return '修改';
    }
  }

  static Color _kindColor(String kind) {
    switch (kind) {
      case 'added':
        return _success;
      case 'deleted':
        return _warning;
      default:
        return _accent;
    }
  }
}

class _EmptyHint extends StatelessWidget {
  const _EmptyHint(this.text);

  final String text;

  @override
  Widget build(BuildContext context) => Padding(
        padding: const EdgeInsets.symmetric(vertical: 12),
        child: Text(text, style: const TextStyle(fontSize: 13, color: _muted)),
      );
}
Widget _sectionTitle(String label) => Text(
      label,
      style: const TextStyle(
        fontSize: 14,
        fontWeight: FontWeight.w600,
        color: _fg,
      ),
    );


/// A read-only summary of a checked delivery application.
///
/// The host opens this only after its own read-only inspection. There is no
/// apply/confirm action: when continuation is possible it must be confirmed
/// separately on the original in-chat card, after this summary is closed.
/// An applied result is reported as such even though it cannot continue.
/// A proven pending result is reported as pending, not as unreliable.
class _DeliveryRecoveryView extends StatelessWidget {
  const _DeliveryRecoveryView({
    required this.remainingPaths,
    required this.conflictingPaths,
    required this.appliedPaths,
    required this.canContinue,
    required this.isApplied,
    required this.isPending,
  });

  final List<String> remainingPaths;
  final List<String> conflictingPaths;
  final List<String> appliedPaths;
  final bool canContinue;
  final bool isApplied;
  final bool isPending;

  @override
  Widget build(BuildContext context) => Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: <Widget>[
          Padding(
            padding: const EdgeInsets.fromLTRB(20, 16, 12, 10),
            child: Row(
              children: <Widget>[
                Expanded(
                  child: Text(
                    isApplied ? '交付应用结果' : '交付应用进度',
                    style: const TextStyle(
                      fontSize: 16,
                      fontWeight: FontWeight.w600,
                      color: _fg,
                    ),
                  ),
                ),
                IconButton(
                  tooltip: '关闭',
                  icon: const Icon(Icons.close, size: 20),
                  color: _muted,
                  focusColor: _accentTint,
                  hoverColor: _accentTint,
                  onPressed: () => Navigator.of(context).maybePop(),
                ),
              ],
            ),
          ),
          const Divider(height: 1, color: _border),
          // The whole summary, not individual rows, scrolls: every path stays
          // reachable when the window is narrower or shorter than the dialog.
          Flexible(
            child: SingleChildScrollView(
              key: const ValueKey<String>('delivery_recovery_scroll'),
              padding: const EdgeInsets.fromLTRB(20, 14, 20, 20),
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: <Widget>[
                  _statusHint(),
                  const SizedBox(height: 14),
                  _section(
                    '剩余变更',
                    remainingPaths,
                    isApplied ? '没有剩余变更' : '尚未确认有剩余变更',
                    const ValueKey<String>('delivery_recovery_remaining'),
                  ),
                  const SizedBox(height: 14),
                  _section(
                    '冲突路径',
                    conflictingPaths,
                    '尚未确认有冲突路径',
                    const ValueKey<String>('delivery_recovery_conflicting'),
                  ),
                  if (conflictingPaths.isNotEmpty)
                    const Padding(
                      padding: EdgeInsets.only(top: 6),
                      child: Text(
                        '与项目后续修改冲突或基线缺失的路径，均保留原文件，不覆盖。',
                        style: TextStyle(fontSize: 11, color: _muted),
                      ),
                    ),
                  const SizedBox(height: 14),
                  _section(
                    '已应用',
                    appliedPaths,
                    '尚未确认有已应用路径',
                    const ValueKey<String>('delivery_recovery_applied'),
                  ),
                ],
              ),
            ),
          ),
        ],
      );

  Widget _statusHint() {
    final IconData icon;
    final Color color;
    final String text;
    if (isApplied) {
      icon = Icons.check_circle_outline;
      color = _success;
      text = '已核对：成果已全部应用，没有待写入的变更。';
    } else if (isPending) {
      icon = Icons.check_circle_outline;
      color = _success;
      text = '已核对：尚未应用，可回到原对话确认应用。';
    } else if (canContinue) {
      icon = Icons.info_outline;
      color = _accent;
      text = '已核对：基线可靠，剩余变更需回原对话单独确认。';
    } else {
      icon = Icons.warning_amber_outlined;
      color = _warning;
      text = '无法继续应用：基线不可靠或结果未知；冲突已保留，未覆盖原文件。';
    }
    return Container(
      decoration: BoxDecoration(
        color: _surface,
        border: Border.all(color: _border),
        borderRadius: BorderRadius.circular(10),
      ),
      padding: const EdgeInsets.all(10),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: <Widget>[
          Icon(icon, size: 18, color: color),
          const SizedBox(width: 8),
          Expanded(
            child: Text(
              text,
              style: TextStyle(fontSize: 13, color: color),
            ),
          ),
        ],
      ),
    );
  }

  Widget _section(String label, List<String> paths, String empty, Key key) =>
      Column(
        key: key,
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: <Widget>[
          _sectionTitle('$label (${paths.length})'),
          const SizedBox(height: 6),
          if (paths.isEmpty)
            _EmptyHint(empty)
          else
            for (final path in paths) _pathRow(path),
        ],
      );

  /// Full, selectable path text: truncation would hide the exact path the
  /// user has to compare against the project.
  Widget _pathRow(String path) => Padding(
        padding: const EdgeInsets.symmetric(vertical: 4),
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: <Widget>[
            const Icon(Icons.description_outlined, size: 16, color: _muted),
            const SizedBox(width: 8),
            Expanded(
              child: SelectableText(
                path,
                style: const TextStyle(
                  fontSize: 13,
                  color: _fg,
                  fontFamily: 'monospace',
                  fontFamilyFallback: _monoFallback,
                ),
              ),
            ),
          ],
        ),
      );
}

/// Open a read-only summary of a checked application. The host decides when
/// to inspect and when (or whether) to ask for consent on the original card.
Future<void> showDeliveryRecoveryDialog({
  required BuildContext context,
  required List<String> remainingPaths,
  required List<String> conflictingPaths,
  required List<String> appliedPaths,
  required bool canContinue,
  required bool isApplied,
  required bool isPending,
}) {
  return showDialog<void>(
    context: context,
    barrierDismissible: true,
    builder: (context) => Dialog(
      clipBehavior: Clip.antiAlias,
      constraints: const BoxConstraints(maxWidth: 720, maxHeight: 640),
      child: _DeliveryRecoveryView(
        remainingPaths: remainingPaths,
        conflictingPaths: conflictingPaths,
        appliedPaths: appliedPaths,
        canContinue: canContinue,
        isApplied: isApplied,
        isPending: isPending,
      ),
    ),
  );
}
/// Open [review] as a non-confirming dialog.
///
/// Only a close affordance is provided. Per requirements §21 and stage 3,
/// applying a delivery can only happen from the original in-chat confirmation
/// card, never from this inspection dialog.
Future<void> showDeliveryReviewDialog({
  required BuildContext context,
  required DeliveryReview review,
}) {
  return showDialog<void>(
    context: context,
    barrierDismissible: true,
    builder: (context) => Dialog(
      clipBehavior: Clip.antiAlias,
      constraints: const BoxConstraints(maxWidth: 920, maxHeight: 740),
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 860),
        child: review,
      ),
    ),
  );
}
