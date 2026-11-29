import 'package:flutter/material.dart';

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
        _header(context),
        Expanded(
          child: SingleChildScrollView(
            padding: const EdgeInsets.fromLTRB(20, 16, 20, 24),
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.stretch,
              children: <Widget>[
                Semantics(
                  label: '事项 $title，负责人 $owner',
                  child: Text(
                    title,
                    style: theme.textTheme.headlineSmall
                        ?.copyWith(fontWeight: FontWeight.w700, fontSize: 17),
                  ),
                ),
                const SizedBox(height: 4),
                Text(
                  owner,
                  style: theme.textTheme.bodySmall
                      ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
                ),
                if (hasBlocker)
                  Container(
                    margin: const EdgeInsets.only(top: 14),
                    padding: const EdgeInsets.symmetric(horizontal: 12, vertical: 10),
                    decoration: BoxDecoration(
                      color: const Color(0x1FB07A17),
                      borderRadius: BorderRadius.circular(9),
                    ),
                    child: Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: <Widget>[
                        const Icon(Icons.report_problem_outlined, size: 16, color: Color(0xFFB07A17)),
                        const SizedBox(width: 8),
                        Expanded(
                          child: Text(
                            '阻塞：$blocker',
                            style: theme.textTheme.bodySmall
                                ?.copyWith(color: const Color(0xFF8A5E12)),
                          ),
                        ),
                      ],
                    ),
                  ),
                for (final branch in forest)
                  _TaskBranch(branch: branch, isRoot: true),
                if (transfers.isNotEmpty)
                  _section(
                    context,
                    '往来',
                    <Widget>[
                      for (final transfer in transfers) _transferTile(context, transfer),
                    ],
                  ),
                if (outcomes.isNotEmpty)
                  _section(
                    context,
                    '成果',
                    <Widget>[
                      for (final outcome in outcomes)
                        Padding(
                          padding: const EdgeInsets.only(bottom: 10),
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

  Widget _header(BuildContext context) {
    final theme = Theme.of(context);
    return Container(
      height: 56,
      padding: const EdgeInsets.symmetric(horizontal: 20),
      decoration: BoxDecoration(
        border: Border(bottom: BorderSide(color: theme.dividerColor)),
      ),
      child: Row(
        children: <Widget>[
          Expanded(
            child: Text(
              '团队现场',
              style: theme.textTheme.titleMedium
                  ?.copyWith(fontWeight: FontWeight.w700),
            ),
          ),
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

  Widget _section(BuildContext context, String label, List<Widget> children) {
    final theme = Theme.of(context);
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: <Widget>[
        const SizedBox(height: 20),
        Text(
          label,
          style: theme.textTheme.labelLarge
              ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
        ),
        const SizedBox(height: 8),
        ...children,
      ],
    );
  }

  Widget _transferTile(BuildContext context, InspectorTransfer transfer) {
    final theme = Theme.of(context);
    return Padding(
      padding: const EdgeInsets.only(bottom: 10),
      child: Container(
        padding: const EdgeInsets.only(left: 10),
        decoration: BoxDecoration(
          border: Border(left: BorderSide(color: theme.dividerColor)),
        ),
        child: Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: <Widget>[
            Text(
              transfer.title,
              style: theme.textTheme.bodyMedium
                  ?.copyWith(fontWeight: FontWeight.w600),
            ),
            const SizedBox(height: 2),
            Text(
              transfer.detail,
              style: theme.textTheme.bodySmall
                  ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
            ),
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
    final meta = <String>[
      task.status,
      if (task.detail != null && task.detail!.trim().isNotEmpty) task.detail!,
    ].join(' · ');

    return Padding(
      padding: EdgeInsets.only(top: isRoot ? 16 : 8),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: <Widget>[
          Row(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: <Widget>[
              _StatusMark(status: task.status),
              const SizedBox(width: 8),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: <Widget>[
                    Text(
                      task.title,
                      style: theme.textTheme.bodyLarge
                          ?.copyWith(fontWeight: FontWeight.w600),
                    ),
                    const SizedBox(height: 2),
                    Text(
                      meta,
                      style: theme.textTheme.bodySmall
                          ?.copyWith(color: theme.colorScheme.onSurfaceVariant),
                    ),
                    if (branch.unknownReason != null)
                      Padding(
                        padding: const EdgeInsets.only(top: 4),
                        child: Text(
                          branch.unknownReason!,
                          style: theme.textTheme.bodySmall
                              ?.copyWith(color: const Color(0xFF8A5E12)),
                        ),
                      ),
                    if (task.onQuote != null)
                      Align(
                        alignment: Alignment.centerLeft,
                        child: TextButton(
                          onPressed: task.onQuote,
                          style: TextButton.styleFrom(
                            padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 2),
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
              margin: const EdgeInsets.only(left: 7, top: 2),
              padding: const EdgeInsets.only(left: 15),
              decoration: BoxDecoration(
                border: Border(
                  left: BorderSide(color: theme.dividerColor, width: 1.4),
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

/// 视觉提示只按状态文案选择颜色与图标，不改变上游状态语义。
class _StatusMark extends StatelessWidget {
  const _StatusMark({required this.status});

  final String status;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final text = status.trim();
    final done = !text.contains('未') &&
        (text.contains('完成') ||
            text.contains('已交付') ||
            text.contains('成功') ||
            text.contains('通过'));
    if (done) {
      return const Padding(
        padding: EdgeInsets.only(top: 1),
        child: Icon(Icons.check_circle, size: 16, color: Color(0xFF278357)),
      );
    }
    final waiting = text.contains('待') ||
        text.contains('阻塞') ||
        text.contains('失败') ||
        text.contains('等待') ||
        text.contains('未知');
    return Padding(
      padding: const EdgeInsets.only(top: 6),
      child: Container(
        width: 8,
        height: 8,
        decoration: BoxDecoration(
          color: waiting ? const Color(0xFFB07A17) : theme.colorScheme.outline,
          shape: BoxShape.circle,
        ),
      ),
    );
  }
}
