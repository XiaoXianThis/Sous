part of 'workspace.dart';

class _ChatCards {
  _ChatCards(WorkspaceController core, Bot bot, List<ChatMessage> messages)
    : items = core.items(bot.id),
      proposals = {for (final proposal in core.proposals(bot.id)) proposal.id: proposal},
      requests = {for (final request in core.implementationRequests(bot.id)) request.id: request} {
    String? previousBotAuthor;
    for (final message in messages) {
      this.messages[message.id] = message;
      final author = message.author == MessageAuthor.bot ? message.authorBotId ?? bot.id : null;
      if (author != null && author == previousBotAuthor) groupedReplies.add(message.id);
      previousBotAuthor = author;
    }
    final ids = <String>{
      if (bot.projectId case final String id) id,
      for (final item in items)
        if (item.projectId case final String id) id,
    };
    for (final id in ids) {
      for (final decision in core.decisions(id)) {
        decisionsByMessage.putIfAbsent(decision.messageId, () => []).add(decision);
        if (decision.replacesId != null) {
          superseded.add(decision.replacesId!);
        }
      }
    }
    for (final item in items) {
      final source = item.sourceMessageId;
      if (source != null) itemsByMessage.putIfAbsent(source, () => []).add(item);
      for (final delivery in core.deliveries(item.id)) {
        deliveries[delivery.id] = delivery;
      }
    }
  }

  final List<WorkItem> items;
  final messages = <String, ChatMessage>{};
  final groupedReplies = <String>{};
  final Map<String, BotProposal> proposals;
  final Map<String, ImplementationRequest> requests;
  final deliveries = <String, Delivery>{};
  final itemsByMessage = <String, List<WorkItem>>{};
  final decisionsByMessage = <String, List<ProjectDecision>>{};
  final superseded = <String>{};
}

extension _WorkspaceCards on _WorkspaceState {
  Widget _messageTile(Bot bot, _Draft draft, _ChatCards records, ChatMessage message) {
    final referenced = records.messages[message.replyToMessageId];
    final proposal = records.proposals[message.proposalId];
    final request = records.requests[message.implementationRequestId];
    final delivery = records.deliveries[message.deliveryId];
    final linkedItem = message.itemId == null ? null : _controller.item(message.itemId!);
    final items = <String, WorkItem>{
      for (final item in records.itemsByMessage[message.id] ?? const <WorkItem>[]) item.id: item,
      if (linkedItem != null && linkedItem.sourceMessageId == message.id) linkedItem.id: linkedItem,
    };
    final projectId = linkedItem?.projectId ?? bot.projectId;
    final fromUser = message.author == MessageAuthor.user;
    final busy = _actions.contains(message.id);
    final recordedDecisions = records.decisionsByMessage[message.id] ?? const <ProjectDecision>[];
    final hasDecision = recordedDecisions.any((decision) => !decision.revoked && !records.superseded.contains(decision.id));
    final author = switch (message.author) {
      MessageAuthor.user => '你',
      MessageAuthor.bot => _botName(message.authorBotId ?? bot.id),
      MessageAuthor.system => '工作台',
    };
    final status = [
      switch (message.status) {
        MessageStatus.pending => '待发送',
        MessageStatus.sending => '正在发送',
        MessageStatus.failed => '未送达',
        MessageStatus.uncertain => '送达待核对',
        MessageStatus.streaming => '回复中',
        MessageStatus.interrupted => '回复已断流',
        MessageStatus.complete || MessageStatus.delivered => null,
      },
      if (message.updated && message.status != MessageStatus.streaming) '已更新',
    ].nonNulls.join(' · ');
    final grouped = records.groupedReplies.contains(message.id);
    final tile = MessageTile(
      text: message.text,
      fromUser: fromUser,
      author: author,
      showAuthor: !grouped,
      authorAvatar: fromUser || grouped ? null : _identityBadge(
        message.author == MessageAuthor.bot ? message.authorBotId ?? bot.id : '',
        author,
        size: 20,
      ),
      status: status.isEmpty ? null : status,
      onRetry: fromUser && message.status == MessageStatus.failed && !busy
          ? () => _perform(message.id, () => _controller.retry(message.id))
          : null,
      onQuote: () => _quote(bot, itemId: message.itemId, replyId: message.id, label: '$author：${_excerpt(message.text.isEmpty ? message.attachments.map((entry) => entry.name).join('、') : message.text)}'),
      onCopy: () => Clipboard.setData(ClipboardData(text: message.text)),
      onDecision: projectId != null && message.text.trim().isNotEmpty && !hasDecision
          ? () => _recordDecision(projectId, message)
          : null,
      attachments: [
        for (final attachment in message.attachments)
          ActionChip(
            avatar: const Icon(Icons.attachment, size: 15),
            label: Text(attachment.name),
            onPressed: () => _openAttachment(attachment),
          ),
      ],
      cards: [
        if (message.status == MessageStatus.uncertain && fromUser)
          Align(alignment: Alignment.centerRight, child: TextButton.icon(
            onPressed: busy ? null : () => _perform(message.id, () => _controller.reconcile(message.id)),
            icon: const Icon(Icons.fact_check_outlined),
            label: const Text('核对送达状态'),
          )),
        if (message.detail case final String detail when detail.isNotEmpty)
          SelectableText(detail, style: const TextStyle(fontSize: 12)),
        if (linkedItem != null && !items.containsKey(linkedItem.id))
          Align(alignment: Alignment.centerLeft, child: TextButton.icon(
            icon: const Icon(Icons.account_tree_outlined, size: 15),
            label: Text(linkedItem.title),
            onPressed: () => _selectItem(draft, linkedItem.id),
          )),
        for (final item in items.values) _itemCard(bot, draft, item),
        if (proposal != null) _proposalCard(proposal),
        if (request != null) _implementationCard(request),
        if (delivery != null) _deliveryCard(delivery, showSummary: message.text != delivery.summary),
        for (final decision in recordedDecisions)
          _decisionNote(decision, message, records.superseded.contains(decision.id)),
      ],
    );
    return Padding(
      padding: const EdgeInsets.only(bottom: 12),
      child: Column(crossAxisAlignment: fromUser ? CrossAxisAlignment.end : CrossAxisAlignment.start, children: [
        if (message.replyToMessageId != null)
          TextButton.icon(
            onPressed: referenced == null ? null : () => _goToMessage(bot.id, referenced.id),
            icon: const Icon(Icons.reply, size: 14),
            label: Text(referenced == null ? '引用的原话不可用' : '引用：${_excerpt(referenced.text)}'),
          ),
        if (message.replyToTaskId != null)
          TextButton.icon(
            onPressed: linkedItem == null ? null : () => _selectItem(draft, linkedItem.id),
            icon: const Icon(Icons.reply, size: 14),
            label: const Text('引用任务发现'),
          ),
        tile,
      ]),
    );
  }

  Widget _itemCard(Bot bot, _Draft draft, WorkItem item) => ItemCard(
    title: item.title,
    summary: '${_botName(item.ownerBotId)}负责${item.detail == null ? '' : ' · ${item.detail}'}',
    status: _workStatus(item.status),
    onOpen: () => _selectItem(draft, item.id),
    onQuote: () => _quote(bot, itemId: item.id, replyId: item.sourceMessageId, label: '事项：${item.title}'),
  );

  Widget _inspector(Bot bot, _Draft draft, WorkItem item, {required bool overlay}) => InspectorPane(
    key: ValueKey(item.id),
    title: item.title,
    owner: _botName(item.ownerBotId),
    tasks: [for (final task in _controller.tasks(item.id)) InspectorTask(
      id: task.id,
      parentId: task.parentId,
      title: task.title,
      status: _workStatus(task.status),
      detail: task.detail,
      onQuote: task.detail == null || task.detail!.trim().isEmpty ? null : () => _quote(
        bot,
        itemId: item.id,
        taskId: task.id,
        dismissInspector: overlay,
        label: '任务发现：${task.title} · ${_excerpt(task.detail!)}',
      ),
    )],
    transfers: [for (final handoff in _controller.handoffs(item.id)) InspectorTransfer(
      title: '${_botName(handoff.fromBotId)} → ${_botName(handoff.toBotId)} · ${_handoffStatus(handoff.status)}',
      detail: [handoff.text, ?handoff.detail].join('\n'),
    )],
    outcomes: [for (final delivery in _controller.deliveries(item.id))
      TextButton.icon(
        onPressed: () => _reviewDelivery(delivery),
        icon: const Icon(Icons.description_outlined, size: 16),
        label: Text('查看交付变更 · ${delivery.changes.length} 项'),
      ),
    ],
    blocker: switch (item.status) {
      WorkStatus.awaitingDecision || WorkStatus.failed || WorkStatus.uncertain => item.detail ?? _workStatus(item.status),
      _ => null,
    },
    onClose: () => _update(() => draft.inspectorVisible = false),
  );

  Widget _proposalCard(BotProposal proposal) {
    final pending = proposal.status == ProposalStatus.pending;
    final busy = _actions.contains(proposal.id);
    final selected = _proposalDirectories[proposal.id];
    final needsDirectory = proposal.projectPath != null || proposal.projectName != null;
    final path = pending ? selected : proposal.projectPath;
    return Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
      ConfirmationCard(
        title: '设岗确认：${proposal.name}',
        summary: proposal.persona,
        details: [
          if (proposal.projectName case final String name) '项目：$name',
          if (proposal.projectPath case final String proposed when pending && selected == null)
            '建议目录：$proposed',
          '项目目录：${path ?? (pending && needsDirectory ? '请使用系统选择器指定' : '不绑定项目')}',
        ],
        status: _proposalStatus(proposal.status),
        confirmLabel: '确认设岗',
        onConfirm: pending && !busy && (!needsDirectory || selected != null) ? () => _perform(proposal.id, () async {
          await _controller.confirmProposal(proposal.id, projectPath: selected);
          if (mounted) _update(() => _proposalDirectories.remove(proposal.id));
        }) : null,
        onCancel: pending && !busy ? () => _perform(proposal.id, () => _controller.rejectProposal(proposal.id)) : null,
      ),
      if (pending)
        TextButton.icon(
          onPressed: busy ? null : () => _chooseDirectory(proposal.id),
          icon: const Icon(Icons.folder_open_outlined),
          label: const Text('选择项目目录'),
        ),
    ]);
  }

  Future<void> _chooseDirectory(String proposalId) async {
    try {
      final selected = await getDirectoryPath();
      if (mounted && selected != null) _update(() => _proposalDirectories[proposalId] = selected);
    } catch (_) {
      _report('无法打开项目目录选择器。');
    }
  }

  Widget _implementationCard(ImplementationRequest request) {
    final actionable = request.status == ProposalStatus.pending && !_actions.contains(request.id);
    return ConfirmationCard(
      title: '确认实施范围',
      summary: request.scope,
      status: _proposalStatus(request.status),
      confirmLabel: '确认实施',
      onConfirm: actionable ? () => _perform(request.id, () => _controller.confirmImplementation(request.id)) : null,
      onCancel: actionable ? () => _perform(request.id, () => _controller.rejectImplementation(request.id)) : null,
    );
  }

  Widget _deliveryCard(Delivery delivery, {bool showSummary = true}) {
    final counts = <ChangeKind, int>{};
    for (final change in delivery.changes) {
      counts.update(change.kind, (count) => count + 1, ifAbsent: () => 1);
    }
    final check = _deliveryChecks[delivery.id];
    final uncertain = delivery.status == DeliveryStatus.uncertain;
    final busy = _actions.contains(delivery.id);
    final canContinue = uncertain && check != null && check.canContinue;
    return ConfirmationCard(
      title: '成果交付',
      summary: showSummary ? delivery.summary : '',
      details: [
        if (counts.isEmpty) '没有文件变更' else
          [for (final kind in ChangeKind.values)
            if (counts[kind] case final int count) '${_changeLabel(kind)} $count 项',
          ].join(' · '),
        if (delivery.verification.isNotEmpty) '验证记录 ${delivery.verification.length} 条，可在变更详情查看',
        if (delivery.detail case final String detail when detail.isNotEmpty) detail,
        if (canContinue)
          '已核对：已应用 ${check.appliedPaths.length} 项 · 剩余 ${check.remainingPaths.length} 项',
      ],
      status: switch (delivery.status) {
        DeliveryStatus.pending => '等待确认应用',
        DeliveryStatus.applying => '正在应用',
        DeliveryStatus.applied => '已应用',
        DeliveryStatus.conflict => '与原目录的后续修改冲突，成果已保留',
        DeliveryStatus.uncertain when canContinue => '剩余变更待确认',
        DeliveryStatus.uncertain when check != null => '仍无法确认应用结果，未继续写入',
        DeliveryStatus.uncertain => '应用结果待核对',
      },
      confirmLabel: canContinue ? '确认继续应用剩余变更' : '确认应用到项目',
      onInspect: () => _reviewDelivery(delivery),
      checkLabel: uncertain ? '核对应用进度' : '查看核对结果',
      onCheck: busy ? null : uncertain
          ? () => _checkDeliveryApplication(delivery.id)
          : check == null ? null : () => _showDeliveryCheck(check),
      onConfirm: busy ? null : switch (delivery.status) {
        DeliveryStatus.pending => () => _perform(delivery.id, () async {
          await _controller.applyDelivery(delivery.id);
        }),
        DeliveryStatus.uncertain when canContinue => () => _perform(delivery.id, () async {
          _deliveryChecks.remove(delivery.id);
          await _controller.continueDeliveryApplication(check);
        }),
        _ => null,
      },
    );
  }

  Future<void> _checkDeliveryApplication(String id) => _perform(id, () async {
    _deliveryChecks.remove(id);
    final check = await _controller.inspectDeliveryApplication(id);
    if (!mounted) return;
    _deliveryChecks[id] = check;
    await _showDeliveryCheck(check);
  });

  Future<void> _showDeliveryCheck(DeliveryApplicationCheck check) =>
      showDeliveryRecoveryDialog(
        context: context,
        appliedPaths: check.appliedPaths,
        remainingPaths: check.remainingPaths,
        conflictingPaths: check.conflictPaths,
        canContinue: check.canContinue,
        isApplied: check.status == DeliveryStatus.applied,
        isPending: check.status == DeliveryStatus.pending,
      );

  Future<void> _reviewDelivery(Delivery delivery) => showDeliveryReviewDialog(
    context: context,
    review: DeliveryReview(
      title: '检查交付变更',
      changes: [for (final change in delivery.changes) DeliveryChangeView(path: change.path, kind: change.kind.name)],
      validation: delivery.verification,
      onDiff: (change) async {
        final kind = ChangeKind.values.byName(change.kind);
        return _displayDiff(await _controller.deliveryDiff(delivery.id, change.path, kind: kind));
      },
    ),
  );

  Widget _decisionNote(ProjectDecision decision, ChatMessage source, bool superseded) => Wrap(
    spacing: 8,
    runSpacing: 4,
    crossAxisAlignment: WrapCrossAlignment.center,
    children: [
      Text(switch (_decisionHistoryStatus(decision, superseded)) {
        final String status => '项目决定 · $status',
        null => '已记为项目决定',
      },
        style: const TextStyle(fontSize: 12, fontWeight: FontWeight.w600)),
      if (!decision.revoked && !superseded) ...[
        if (decision.text != source.text) SelectableText(decision.text),
        TextButton(onPressed: () => _recordDecision(decision.projectId, source, existing: decision), child: const Text('更正')),
        TextButton(onPressed: () => _perform(decision.id, () => _controller.revokeDecision(decision.id)), child: const Text('撤销')),
      ],
    ],
  );

  Future<void> _recordDecision(String projectId, ChatMessage source, {ProjectDecision? existing}) async {
    var text = existing?.text ?? source.text;
    final decided = await showDialog<String>(context: context, builder: (context) => AlertDialog(
      title: Text(existing == null ? '标记为项目决定' : '更正项目决定'),
      content: SizedBox(
        width: 420,
        child: TextFormField(
          initialValue: text,
          autofocus: true,
          minLines: 2,
          maxLines: 8,
          decoration: InputDecoration(labelText: '要记录的依据 · ${_projectName(projectId)}'),
          onChanged: (value) => text = value,
        ),
      ),
      actions: [
        TextButton(onPressed: () => Navigator.pop(context), child: const Text('取消')),
        FilledButton(onPressed: () { if (text.trim().isNotEmpty) Navigator.pop(context, text.trim()); }, child: const Text('记录决定')),
      ],
    ));
    if (mounted && decided != null) {
      await _perform(source.id, () async {
        await _controller.markDecision(projectId, source.id, text: decided, replacesId: existing?.id);
      });
    }
  }

  Widget _approvalCard(RuntimeApproval approval) {
    final busy = _actions.contains(approval.id);
    return Padding(
      padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 4),
      child: ConfirmationCard(
        title: 'OMP 请求 · ${approval.title ?? '需要答复'}',
        summary: approval.message ?? '',
        confirmLabel: switch (approval.method) {'confirm' => '允许', 'select' => '选择答复', _ => '输入答复'},
        cancelLabel: approval.method == 'confirm' ? '拒绝' : '取消',
        onConfirm: busy ? null : () => _answerApproval(approval),
        onCancel: busy ? null : () => _perform(approval.id, () => _controller.respondApproval(approval.id, approval.method == 'confirm' ? false : null)),
      ),
    );
  }

  Future<void> _answerApproval(RuntimeApproval approval) async {
    if (approval.method == 'confirm') {
      await _perform(approval.id, () => _controller.respondApproval(approval.id, true));
      return;
    }
    var input = '';
    final response = await showDialog<String>(context: context, builder: (context) => AlertDialog(
      title: Text(approval.title ?? '回复 OMP 请求'),
      content: approval.method == 'select'
          ? SizedBox(width: 420, child: SingleChildScrollView(child: Column(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            mainAxisSize: MainAxisSize.min,
            children: [for (final option in approval.options) TextButton(onPressed: () => Navigator.pop(context, option), child: Text(option))],
          )))
          : TextField(autofocus: true, maxLines: approval.method == 'editor' ? 8 : 1, onChanged: (value) => input = value),
      actions: [
        TextButton(onPressed: () => Navigator.pop(context), child: const Text('返回')),
        if (approval.method != 'select') FilledButton(onPressed: () => Navigator.pop(context, input), child: const Text('提交答复')),
      ],
    ));
    if (mounted && response != null) {
      await _perform(approval.id, () => _controller.respondApproval(approval.id, response));
    }
  }
}

String _excerpt(String text) {
  final line = text.trim().replaceAll('\n', ' ').replaceAll('\r', ' ');
  if (line.length <= 72) return line;
  final short = line.characters.take(72).toString();
  return short == line ? line : '$short…';
}

String _workStatus(WorkStatus status) => switch (status) {
  WorkStatus.pending => '待处理',
  WorkStatus.running => '进行中',
  WorkStatus.awaitingDecision => '等待决定',
  WorkStatus.completed => '已完成',
  WorkStatus.failed => '失败',
  WorkStatus.stopped => '已停止',
  WorkStatus.uncertain => '待核对',
};

String _handoffStatus(HandoffStatus status) => switch (status) {
  HandoffStatus.pending => '待投递',
  HandoffStatus.dispatching => '投递中',
  HandoffStatus.delivered => '已投递',
  HandoffStatus.completed => '已完成',
  HandoffStatus.uncertain => '待核对',
};

String _proposalStatus(ProposalStatus status) => switch (status) {
  ProposalStatus.pending => '等待确认',
  ProposalStatus.confirmed => '已确认',
  ProposalStatus.rejected => '已取消',
};

String _changeLabel(ChangeKind kind) => switch (kind) {
  ChangeKind.added => '新增',
  ChangeKind.modified => '修改',
  ChangeKind.deleted => '删除',
};

String _displayDiff(DeliveryDiff diff) {
  if (diff.isDirectory) return '${_changeLabel(diff.kind)}目录：${diff.path}';
  try {
    final before = diff.before == null ? null : utf8.decode(diff.before!);
    final after = diff.after == null ? null : utf8.decode(diff.after!);
    if (before?.contains('\u0000') == true || after?.contains('\u0000') == true) throw const FormatException();
    return [
      if (before != null) '── 原内容 (${diff.before!.length} 字节) ──\n$before',
      if (after != null) '── 交付内容 (${diff.after!.length} 字节) ──\n$after',
    ].join('\n\n');
  } on FormatException {
    return '此文件不能按 UTF-8 文本预览。\n原文件：${diff.before?.length ?? 0} 字节 · 交付文件：${diff.after?.length ?? 0} 字节';
  }
}

String? _decisionHistoryStatus(ProjectDecision decision, bool superseded) =>
    superseded ? '已更正' : decision.revoked ? '已撤销' : null;
