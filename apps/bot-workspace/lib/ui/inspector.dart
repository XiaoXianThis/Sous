import 'package:flutter/material.dart';

// 核准视觉：白底/安静表面 + 1px 细边框；强调色只留给主操作。
const Color _kFg = Color(0xFF20232B);
const Color _kMuted = Color(0xFF616772);
const Color _kWarning = Color(0xFFB07A17);
const Color _kSuccess = Color(0xFF278357);
const Color _kBorder = Color(0xFFD5D9DF);

// 核准字阶：标题 15/22/600，正文 14/22/400，元信息 12/18/400。
const TextStyle _headline = TextStyle(
  fontSize: 15,
  height: 22 / 15,
  fontWeight: FontWeight.w600,
  color: _kFg,
);
const TextStyle _body = TextStyle(
  fontSize: 14,
  height: 22 / 14,
  fontWeight: FontWeight.w400,
  color: _kFg,
);
const TextStyle _meta = TextStyle(
  fontSize: 12,
  height: 18 / 12,
  fontWeight: FontWeight.w400,
  color: _kMuted,
);

/// 状态只按文案分类，形状 + 文字同时表达，不改变上游状态语义。
enum _StatusKind { done, pending, failed, uncertain, active, todo }

_StatusKind _statusKind(String status) {
  final text = status.trim();
  if (text.contains('失败') || text.contains('错误')) return _StatusKind.failed;
  if (text == '等待决定' ||
      text.contains('待确认') ||
      text.contains('待核对') ||
      text.contains('待拍板') ||
      text.contains('阻塞')) {
    return _StatusKind.pending;
  }
  if (!text.contains('未') &&
      (text.contains('完成') ||
          text.contains('已交付') ||
          text.contains('成功') ||
          text.contains('通过'))) {
    return _StatusKind.done;
  }
  if (text.contains('未知') || text.contains('不确定')) {
    return _StatusKind.uncertain;
  }
  if (text.contains('进行中') ||
      text.contains('运行中') ||
      text.contains('执行中') ||
      text.contains('处理中')) {
    return _StatusKind.active;
  }
  return _StatusKind.todo;
}

/// 右栏检查器中的一条任务记录，字段均来自上游已识别的结构化证据。
class InspectorTask {
  const InspectorTask({
    required this.id,
    required this.title,
    required this.status,
    this.parentId,
    this.detail,
    this.onQuote,
  });

  /// 上游给出的稳定标识，只用它还原父子边，不从文案推断归属。
  final String id;
  final String title;
  final String status;

  /// 已知的直属父任务标识；为空表示已知的根任务。
  final String? parentId;
  final String? detail;

  /// 仅由节点上的显式「引用」按钮触发；浏览右栏不改输入归属。
  final VoidCallback? onQuote;
}

/// 事项往来的一条可追溯记录，只作展示，不充当聊天输入。
class InspectorTransfer {
  const InspectorTransfer({required this.title, required this.detail});

  final String title;
  final String detail;
}

/// C 稿右侧「团队现场」检查器：负责人、任务树、阻塞、往来与成果。
class InspectorPane extends StatelessWidget {
  const InspectorPane({
    super.key,
    required this.title,
    required this.owner,
    required this.tasks,
    this.transfers = const <InspectorTransfer>[],
    this.outcomes = const <Widget>[],
    this.blocker,
    required this.onClose,
  });

  final String title;
  final String owner;
  final List<InspectorTask> tasks;
  final List<InspectorTransfer> transfers;
  final List<Widget> outcomes;
  final String? blocker;
  final VoidCallback onClose;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final forest = _buildForest(tasks);
    final hasBlocker = blocker != null && blocker!.trim().isNotEmpty;

    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        _header(theme),
        Expanded(
          child: SingleChildScrollView(
            padding: const EdgeInsets.all(16),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: <Widget>[
                Semantics(
                  label: '事项 $title，负责人 $owner',
                  child: Text(title, style: _headline),
                ),
                const SizedBox(height: 4),
                Text(owner, style: _meta),
                if (hasBlocker)
                  Container(
                    margin: const EdgeInsets.only(top: 12),
                    padding: const EdgeInsets.all(12),
                    decoration: BoxDecoration(
                      color: Colors.white,
                      borderRadius: BorderRadius.circular(12),
                      border: Border.all(color: _kBorder),
                    ),
                    child: Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: <Widget>[
                        const Icon(Icons.report_problem_outlined,
                            size: 16, color: _kWarning),
                        const SizedBox(width: 8),
                        Expanded(
                          child: Text(
                            '阻塞：$blocker',
                            style: _meta.copyWith(color: _kWarning),
                          ),
                        ),
                      ],
                    ),
                  ),
                for (final branch in forest)
                  _TaskBranch(branch: branch, isRoot: true),
                if (transfers.isNotEmpty)
                  _section(
                    '往来',
                    <Widget>[
                      for (final transfer in transfers) _transferTile(transfer),
                    ],
                  ),
                if (outcomes.isNotEmpty)
                  _section(
                    '成果',
                    <Widget>[
                      for (final outcome in outcomes)
                        Padding(
                          padding: const EdgeInsets.only(bottom: 12),
                          child: outcome,
                        ),
                    ],
                  ),
              ],
            ),
          ),
        ),
      ],
    );
  }

  Widget _header(ThemeData theme) {
    return Container(
      height: 56,
      padding: const EdgeInsets.symmetric(horizontal: 16),
      decoration: BoxDecoration(
        color: Colors.white,
        border: Border(bottom: BorderSide(color: theme.dividerColor)),
      ),
      child: Row(
        children: <Widget>[
          Expanded(child: Text('团队现场', style: _headline)),
          IconButton(
            tooltip: '收起',
            visualDensity: VisualDensity.compact,
            icon: const Icon(Icons.close, size: 18),
            onPressed: onClose,
          ),
        ],
      ),
    );
  }

  Widget _section(String label, List<Widget> children) {
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        const SizedBox(height: 24),
        Text(label, style: _meta),
        const SizedBox(height: 8),
        ...children,
      ],
    );
  }

  Widget _transferTile(InspectorTransfer transfer) {
    return Padding(
      padding: const EdgeInsets.only(bottom: 12),
      child: Container(
        padding: const EdgeInsets.only(left: 12),
        decoration: BoxDecoration(
          border: Border(left: BorderSide(color: _kBorder)),
        ),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: <Widget>[
            Text(transfer.title, style: _body),
            const SizedBox(height: 4),
            Text(transfer.detail, style: _meta),
          ],
        ),
      ),
    );
  }
}

class _Branch {
  const _Branch._(this.task, this.children, this.unknownReason);

  final InspectorTask task;
  final List<_Branch> children;

  /// 只在父节点证据缺失、成环或标识重复时给出，绝不推断一条边。
  final String? unknownReason;
}

/// 只用 [InspectorTask.parentId] 还原父子边；无法证实的节点留在顶层并标注未知。
List<_Branch> _buildForest(List<InspectorTask> tasks) {
  final byId = <String, InspectorTask>{};
  final duplicates = <InspectorTask>[];
  final order = <String, int>{};
  for (var i = 0; i < tasks.length; i++) {
    final task = tasks[i];
    if (byId.containsKey(task.id)) {
      duplicates.add(task);
    } else {
      byId[task.id] = task;
      order[task.id] = i;
    }
  }

  final cycles = _cycleIds(byId);
  final children = <String, List<InspectorTask>>{};
  final topTasks = <InspectorTask>[];
  final unknownReasons = <String, String>{};

  for (final task in byId.values) {
    final parentId = task.parentId;
    String? reason;
    if (cycles.contains(task.id)) {
      reason = '父子关系成环，未推断归属';
    } else if (parentId != null &&
        (parentId == task.id || !byId.containsKey(parentId))) {
      reason = '未找到可证实的父节点 $parentId，归属未知';
    }

    if (reason != null) {
      topTasks.add(task);
      unknownReasons[task.id] = reason;
    } else if (parentId == null) {
      topTasks.add(task);
    } else {
      children.putIfAbsent(parentId, () => <InspectorTask>[]).add(task);
    }
  }

  for (final siblings in children.values) {
    siblings.sort((a, b) => order[a.id]!.compareTo(order[b.id]!));
  }

  _Branch makeBranch(InspectorTask task, String? reason) {
    return _Branch._(
      task,
      <_Branch>[
        for (final child in children[task.id] ?? const <InspectorTask>[])
          makeBranch(child, null),
      ],
      reason,
    );
  }

  return <_Branch>[
    for (final task in topTasks) makeBranch(task, unknownReasons[task.id]),
    for (final task in duplicates)
      _Branch._(task, const <_Branch>[], '标识重复，未并入已知节点'),
  ];
}

/// 沿已识别的 parentId 回溯，找出不能作为父子树根使用的环路成员。
Set<String> _cycleIds(Map<String, InspectorTask> byId) {
  final result = <String>{};
  for (final id in byId.keys) {
    final seen = <String>{};
    final path = <String>[];
    var cursor = id;
    while (true) {
      if (!seen.add(cursor)) {
        result.addAll(path.sublist(path.indexOf(cursor)));
        break;
      }
      final task = byId[cursor];
      if (task == null) break;
      path.add(cursor);
      final parentId = task.parentId;
      if (parentId == null || parentId == cursor || !byId.containsKey(parentId)) {
        break;
      }
      cursor = parentId;
    }
  }
  return result;
}

class _TaskBranch extends StatelessWidget {
  const _TaskBranch({required this.branch, required this.isRoot});

  final _Branch branch;
  final bool isRoot;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final task = branch.task;
    final kind = _statusKind(task.status);
    final detail = task.detail?.trim() ?? '';

    return Padding(
      padding: EdgeInsets.only(top: isRoot ? 12 : 8),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: <Widget>[
          Row(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: <Widget>[
              _StatusMark(kind: kind),
              const SizedBox(width: 8),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: <Widget>[
                    Text(task.title, style: _headline),
                    const SizedBox(height: 4),
                    // 状态形状 + 文字同时呈现；文字不省略，便于灰度辨认。
                    Text(
                      task.status,
                      style: _meta.copyWith(color: _statusColor(kind, theme)),
                    ),
                    if (detail.isNotEmpty) ...<Widget>[
                      const SizedBox(height: 4),
                      Text(detail, style: _meta),
                    ],
                    if (branch.unknownReason != null)
                      Padding(
                        padding: const EdgeInsets.only(top: 4),
                        child: Text(
                          branch.unknownReason!,
                          style: _meta.copyWith(color: _kWarning),
                        ),
                      ),
                    if (task.onQuote != null)
                      Align(
                        alignment: Alignment.centerLeft,
                        child: TextButton(
                          onPressed: task.onQuote,
                          style: TextButton.styleFrom(
                            padding: const EdgeInsets.symmetric(
                                horizontal: 8, vertical: 4),
                            minimumSize: Size.zero,
                            tapTargetSize: MaterialTapTargetSize.shrinkWrap,
                          ),
                          child: const Text('引用此发现'),
                        ),
                      ),
                  ],
                ),
              ),
            ],
          ),
          if (branch.children.isNotEmpty)
            Container(
              margin: const EdgeInsets.only(left: 8, top: 4),
              padding: const EdgeInsets.only(left: 8),
              decoration: BoxDecoration(
                border: Border(
                  left: BorderSide(color: _kBorder, width: 1),
                ),
              ),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.stretch,
                children: <Widget>[
                  for (final child in branch.children)
                    _TaskBranch(branch: child, isRoot: false),
                ],
              ),
            ),
        ],
      ),
    );
  }
}

Color _statusColor(_StatusKind kind, ThemeData theme) {
  switch (kind) {
    case _StatusKind.done:
      return _kSuccess;
    case _StatusKind.pending:
      return _kWarning;
    case _StatusKind.failed:
      return theme.colorScheme.error;
    case _StatusKind.uncertain:
    case _StatusKind.active:
    case _StatusKind.todo:
      return _kMuted;
  }
}

/// 视觉提示只按状态文案选择形状与颜色，不改变上游状态语义；
/// 六种状态形状各异，灰度下仍可区分。
class _StatusMark extends StatelessWidget {
  const _StatusMark({required this.kind});

  final _StatusKind kind;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final color = _statusColor(kind, theme);
    final Widget shape;
    switch (kind) {
      case _StatusKind.done:
        shape = Icon(Icons.check_circle, size: 16, color: color);
        break;
      case _StatusKind.pending:
        shape = Icon(Icons.error_outline, size: 16, color: color);
        break;
      case _StatusKind.failed:
        shape = Icon(Icons.cancel, size: 16, color: color);
        break;
      case _StatusKind.uncertain:
        shape = Icon(Icons.help_outline, size: 16, color: color);
        break;
      case _StatusKind.active:
        shape = SizedBox(
          width: 16,
          height: 16,
          child: CircularProgressIndicator(
            value: 0.5,
            strokeWidth: 2,
            color: color,
            backgroundColor: _kBorder,
          ),
        );
        break;
      case _StatusKind.todo:
        shape = Icon(Icons.radio_button_unchecked, size: 16, color: color);
        break;
    }
    return Padding(
      padding: const EdgeInsets.only(top: 2),
      child: SizedBox(width: 16, height: 16, child: shape),
    );
  }
}
