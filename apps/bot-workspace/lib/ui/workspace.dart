import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:desktop_drop/desktop_drop.dart';
import 'package:file_selector/file_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:super_clipboard/super_clipboard.dart';

import '../core/workspace_controller.dart';
import 'chat_timeline.dart';
import 'composer.dart';
import 'delivery_review.dart';
import 'inspector.dart';
import 'item_cards.dart';
import 'message_tile.dart';
import 'search_panel.dart';

part 'workspace_cards.dart';

class Workspace extends StatefulWidget {
  const Workspace({super.key, required this.controller, required this.onSettings});

  final WorkspaceController controller;
  final VoidCallback onSettings;

  @override
  State<Workspace> createState() => _WorkspaceState();
}

class _Draft {
  final text = TextEditingController();
  final focus = FocusNode();
  final attachments = <({Attachment attachment, Uint8List? preview})>[];
  final reading = ChatReadingPosition();
  String? itemId;
  String? replyId;
  String? reference;
  String? taskId;
  String? selectedItemId;
  bool inspectorVisible = false;
  String? targetMessageId;
  int navigation = 0;

  void forgetReference() {
    itemId = null;
    replyId = null;
    reference = null;
    taskId = null;
  }

  void dispose() {
    text.dispose();
    focus.dispose();
  }
}

class _WorkspaceState extends State<Workspace> {
  final _drafts = <String, _Draft>{};
  final _actions = <String>{};
  final _deliveryChecks = <String, DeliveryApplicationCheck>{};
  final _proposalDirectories = <String, String>{};
  String? _activeBotId;
  bool _dropping = false;

  WorkspaceController get _controller => widget.controller;

  _Draft _draft(String botId) => _drafts.putIfAbsent(botId, _Draft.new);
  String _botName(String id) => _controller.bots.where((bot) => bot.id == id).firstOrNull?.name ?? '未知联系人';

  void _update(VoidCallback change) => setState(change);

  @override
  void dispose() {
    for (final draft in _drafts.values) {
      draft.dispose();
    }
    super.dispose();
  }

  void _report(String message) {
    if (!mounted) return;
    ScaffoldMessenger.of(context)
      ..hideCurrentSnackBar()
      ..showSnackBar(SnackBar(content: Text(message)));
  }

  Future<void> _perform(String id, Future<void> Function() action) async {
    if (_actions.contains(id)) return;
    setState(() => _actions.add(id));
    try {
      await action();
    } catch (_) {
      _report('操作未完成。请核对当前状态后再试。');
    } finally {
      if (mounted) setState(() => _actions.remove(id));
    }
  }

  void _switchBot(String id) => setState(() {
    _activeBotId = id;
    _dropping = false;
  });

  void _goToMessage(String botId, String messageId) {
    if (!_controller.messages(botId).any((message) => message.id == messageId)) {
      _report('找不到引用的原话。');
      return;
    }
    setState(() {
      _activeBotId = botId;
      final draft = _draft(botId);
      draft.targetMessageId = messageId;
      draft.navigation++;
    });
  }

  void _quote(Bot bot, {String? itemId, String? replyId, String? taskId,
      bool dismissInspector = false, required String label}) {
    final draft = _draft(bot.id);
    setState(() {
      draft.itemId = itemId;
      draft.replyId = replyId;
      draft.reference = label;
      draft.taskId = taskId;
      if (dismissInspector) draft.inspectorVisible = false;
    });
    draft.focus.requestFocus();
  }

  void _selectItem(_Draft draft, String itemId) => setState(() {
    draft.selectedItemId = itemId;
    draft.inspectorVisible = true;
  });

  Future<void> _send(Bot bot, _Draft draft) async {
    final text = draft.text.text;
    if (text.trim().isEmpty && draft.attachments.isEmpty) return;
    final editingValue = draft.text.value;
    final attachments = List.of(draft.attachments);
    final (itemId, replyId, reference, taskId) = (
      draft.itemId, draft.replyId, draft.reference, draft.taskId,
    );
    setState(() {
      draft.text.clear();
      draft.attachments.clear();
      draft.forgetReference();
    });
    try {
      await _controller.send(
        bot.id,
        text,
        replyToMessageId: replyId,
        replyToTaskId: taskId,
        itemId: itemId,
        attachments: attachments.map((entry) => entry.attachment).toList(),
      );
    } catch (_) {
      if (!mounted) return;
      setState(() {
        if (draft.text.text.isEmpty) {
          draft.text.value = editingValue;
        } else if (text.isNotEmpty) {
          final merged = '$text\n${draft.text.text}';
          draft.text.value = TextEditingValue(
            text: merged,
            selection: TextSelection.collapsed(offset: merged.length),
          );
        }
        draft.attachments.insertAll(0, attachments);
        if (draft.reference == null) {
          draft.itemId = itemId;
          draft.replyId = replyId;
          draft.reference = reference;
          draft.taskId = taskId;
        }
      });
      _report('消息未保存，已保留在输入框。');
    }
  }

  Future<void> _browse(_Draft draft) async {
    try {
      final files = await openFiles();
      await _attach(draft, files.map((file) => file.path));
    } catch (_) {
      _report('无法选取附件。');
    }
  }

  Future<void> _attach(_Draft draft, Iterable<String> paths) async {
    for (final path in paths) {
      try {
        final attachment = await _controller.importAttachment(path);
        if (!mounted) return;
        setState(() => draft.attachments.add((attachment: attachment, preview: null)));
      } catch (_) {
        _report('有附件无法加入，可改用文件选择器重试。');
      }
    }
  }

  Future<bool> _pasteImage(_Draft draft) async {
    try {
      final reader = await SystemClipboard.instance?.read();
      if (reader == null || !reader.canProvide(Formats.png)) return false;
      final completion = Completer<Uint8List>();
      final progress = reader.getFile(
        Formats.png,
        (file) async {
          try {
            completion.complete(await file.readAll());
          } catch (error, stack) {
            completion.completeError(error, stack);
          }
        },
        onError: (error) => completion.completeError(error),
      );
      if (progress == null) return false;
      final bytes = await completion.future;
      final attachment = await _controller.importAttachmentBytes('截图.png', bytes);
      if (mounted) {
        setState(() => draft.attachments.add((attachment: attachment, preview: bytes)));
      }
      return true;
    } catch (_) {
      _report('无法粘贴剪贴板图片。');
      return false;
    }
  }

  Future<void> _openSearch() => showDialog<void>(
    context: context,
    builder: (dialogContext) => Dialog(
      child: SizedBox(
        width: 580,
        height: 560,
        child: Padding(
          padding: const EdgeInsets.all(20),
          child: SearchPanel(
            bots: [for (final bot in _controller.bots) SearchScope(id: bot.id, title: bot.name)],
            projects: [for (final project in _controller.projects) SearchScope(id: project.id, title: project.name)],
            onSearch: (query, botId, projectId) async => _search(query, botId, projectId),
            onOpen: (hit) {
              Navigator.of(dialogContext).pop();
              _goToMessage(hit.botId, hit.messageId);
            },
          ),
        ),
      ),
    ),
  );

  List<SearchHit> _search(String query, String? botId, String? projectId) {
    final replacedByProject = <String, Set<String>>{};
    String decisionTitle(ProjectDecision decision) {
      final replaced = decision.revoked && replacedByProject.putIfAbsent(
        decision.projectId,
        () => {
          for (final entry in _controller.decisions(decision.projectId)) ?entry.replacesId,
        },
      ).contains(decision.id);
      final status = _decisionHistoryStatus(decision, replaced);
      return ['项目决定', _projectName(decision.projectId), ?status].join(' · ');
    }
    return [
      if (projectId == null)
        for (final message in _controller.searchMessages(query, botId: botId))
          SearchHit(id: 'message:${message.id}', botId: message.botId, messageId: message.id,
            title: _botName(message.botId), excerpt: message.text),
      if (botId == null || projectId != null)
        for (final decision in _controller.searchDecisions(query, projectId: projectId))
          if (botId == null || decision.botId == botId)
            SearchHit(id: 'decision:${decision.id}', botId: decision.botId,
              messageId: decision.messageId, title: decisionTitle(decision), excerpt: decision.text),
    ];
  }

  String _projectName(String id) => _controller.projects.where((project) => project.id == id).firstOrNull?.name ?? '项目';

  @override
  Widget build(BuildContext context) => Scaffold(
    body: ListenableBuilder(
      listenable: _controller,
      builder: (context, _) {
        final bots = _controller.bots;
        final active = bots.where((bot) => bot.id == _activeBotId).firstOrNull ?? bots.firstOrNull;
        return LayoutBuilder(builder: (context, size) {
          final compact = size.maxWidth < 800;
          final docked = size.maxWidth >= 1100;
          final draft = active == null ? null : _draft(active.id);
          final item = draft?.selectedItemId == null ? null : _controller.item(draft!.selectedItemId!);
          final inspector = item == null || !draft!.inspectorVisible
              ? null : _inspector(active!, draft, item, overlay: !docked);
          return CallbackShortcuts(
            bindings: {
              const SingleActivator(LogicalKeyboardKey.keyK, control: true): _openSearch,
              const SingleActivator(LogicalKeyboardKey.keyK, meta: true): _openSearch,
              if (inspector != null)
                const SingleActivator(LogicalKeyboardKey.escape): () => setState(() => draft!.inspectorVisible = false),
            },
            child: Focus(
              autofocus: true,
              child: Row(children: [
                SizedBox(width: compact ? 56 : 176, child: _sidebar(bots, active, compact)),
                const VerticalDivider(width: 1),
                Expanded(child: Stack(children: [
                  Positioned.fill(child: active == null ? const Center(child: Text('没有联系人')) : _conversation(active, draft!)),
                  if (!docked && inspector != null)
                    Positioned(
                      top: 0, right: 0, bottom: 0,
                      width: (size.maxWidth - 57).clamp(0.0, 320.0).toDouble(),
                      child: Material(elevation: 6, child: inspector),
                    ),
                ])),
                if (docked && inspector != null) ...[
                  const VerticalDivider(width: 1),
                  SizedBox(width: 244, child: inspector),
                ],
              ]),
            ),
          );
        });
      },
    ),
  );

  Widget _sidebar(List<Bot> bots, Bot? active, bool compact) => Material(
    color: const Color(0xfff6f7f9),
    child: Column(crossAxisAlignment: CrossAxisAlignment.stretch, children: [
      SizedBox(height: 54, child: Row(children: [
        if (!compact)
          const Expanded(child: Padding(
            padding: EdgeInsets.only(left: 16),
            child: Text('会话', style: TextStyle(fontSize: 15, height: 22 / 15, fontWeight: FontWeight.w600)),
          )),
        IconButton(tooltip: '搜索消息和决定', icon: const Icon(Icons.search), onPressed: _openSearch),
      ])),
      Expanded(child: ListView.builder(
        padding: EdgeInsets.symmetric(horizontal: compact ? 4 : 8),
        itemCount: bots.length,
        itemBuilder: (context, index) {
          final bot = bots[index];
          final selected = bot.id == active?.id;
          return Tooltip(
            message: bot.name,
            child: ListTile(
              dense: true,
              contentPadding: EdgeInsets.symmetric(horizontal: compact ? 8 : 10),
              minLeadingWidth: 16,
              horizontalTitleGap: 10,
              shape: RoundedRectangleBorder(borderRadius: BorderRadius.circular(9)),
              leading: _identityBadge(bot.id, bot.name, selected: selected, size: compact ? 24 : 28),
              title: compact ? null : Text(bot.name, overflow: TextOverflow.ellipsis,
                style: TextStyle(fontSize: 14, height: 22 / 14,
                  fontWeight: selected ? FontWeight.w600 : FontWeight.w400)),
              subtitle: compact || bot.projectId == null ? null : Text(
                _projectName(bot.projectId!), overflow: TextOverflow.ellipsis,
                style: const TextStyle(fontSize: 12, height: 1.5, color: Color(0xff616772)),
              ),
              selected: selected,
              selectedTileColor: const Color(0xffe6eafb),
              onTap: () => _switchBot(bot.id),
            ),
          );
        },
      )),
      const Divider(height: 1),
      if (compact)
        IconButton(tooltip: '模型设置', icon: const Icon(Icons.settings_outlined), onPressed: widget.onSettings)
      else
        ListTile(dense: true, leading: const Icon(Icons.settings_outlined), title: const Text('模型设置'), onTap: widget.onSettings),
    ]),
  );

  Widget _identityBadge(String id, String name, {bool selected = false, required double size}) {
    final supervisor = id == 'supervisor';
    final initials = name.trim().characters;
    return SizedBox.square(dimension: size, child: DecoratedBox(
      decoration: BoxDecoration(
        color: supervisor ? const Color(0xff405bc3)
            : selected ? const Color(0xffd9e1fb) : const Color(0xffe8edf2),
        borderRadius: BorderRadius.circular(size / 4),
      ),
      child: Center(child: supervisor
          ? Icon(Icons.diamond_outlined, size: size * .62, color: Colors.white)
          : Text(initials.isEmpty ? '·' : initials.first, style: TextStyle(
              fontSize: size * .5, fontWeight: FontWeight.w600,
              color: selected ? const Color(0xff405bc3) : const Color(0xff3e4e61),
            ))),
    ));
  }

  Widget _readingColumn(Widget child) => Align(
    alignment: Alignment.topCenter,
    child: ConstrainedBox(
      constraints: const BoxConstraints(maxWidth: 704),
      child: child,
    ),
  );

  Widget _emptyConversation(Bot bot) => Center(
    child: SingleChildScrollView(
      padding: const EdgeInsets.all(24),
      child: Column(mainAxisSize: MainAxisSize.min, children: [
        _identityBadge(bot.id, bot.name, size: 48),
        const SizedBox(height: 16),
        Text('和${bot.name}聊聊', textAlign: TextAlign.center,
          style: const TextStyle(fontSize: 20, height: 1.4, fontWeight: FontWeight.w600)),
        const SizedBox(height: 8),
        ConstrainedBox(
          constraints: const BoxConstraints(maxWidth: 360),
          child: Text(
            bot.projectId == null ? '说说你想解决的问题，或告诉主管你希望推进哪项工作。' : '可以先问问项目现状，或说说希望推进的下一步。',
            textAlign: TextAlign.center,
            style: const TextStyle(fontSize: 14, height: 22 / 14, color: Color(0xff616772)),
          ),
        ),
      ]),
    ),
  );

  Widget _conversation(Bot bot, _Draft draft) {
    final messages = _controller.messages(bot.id);
    final cards = _ChatCards(_controller, bot, messages);
    final target = draft.targetMessageId;
    draft.targetMessageId = null;
    final approvals = _controller.approvals(bot.id);
    return Column(children: [
      SizedBox(height: 54, child: Padding(
        padding: const EdgeInsets.symmetric(horizontal: 16),
        child: Row(children: [
          _identityBadge(bot.id, bot.name, size: 28),
          const SizedBox(width: 12),
          Expanded(child: Text(bot.name, overflow: TextOverflow.ellipsis,
            style: const TextStyle(fontSize: 15, height: 22 / 15, fontWeight: FontWeight.w600))),
          if (cards.items.isNotEmpty)
            PopupMenuButton<String>(
              tooltip: '查看会话事项',
              icon: const Icon(Icons.view_sidebar_outlined),
              initialValue: draft.selectedItemId,
              onSelected: (id) => _selectItem(draft, id),
              itemBuilder: (_) => [for (final item in cards.items) PopupMenuItem(value: item.id, child: Text(item.title))],
            ),
        ]),
      )),
      const Divider(height: 1),
      if (_controller.modelAuthenticationRejected(bot.id))
        Padding(
          padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 4),
          child: Row(children: [
            const Icon(Icons.warning_amber_outlined, size: 16),
            const SizedBox(width: 8),
            const Expanded(child: Text('模型服务拒绝了当前凭据。', style: TextStyle(fontSize: 12))),
            TextButton(onPressed: widget.onSettings, child: const Text('打开模型设置')),
          ]),
        )
      else if (_controller.runtimeDisconnected(bot.id))
        const Padding(
          padding: EdgeInsets.symmetric(horizontal: 16, vertical: 8),
          child: Row(children: [Icon(Icons.cloud_off, size: 16), SizedBox(width: 8),
            Expanded(child: Text('与运行时断开连接。仍可输入和发送。', style: TextStyle(fontSize: 12)))]),
        ),
      if (_controller.awaitingFirstReply(bot.id))
        Semantics(
          liveRegion: true,
          child: _readingColumn(const Align(
            alignment: AlignmentDirectional.centerStart,
            child: Padding(
              padding: EdgeInsets.symmetric(horizontal: 20, vertical: 8),
              child: Text('消息已送达，等待模型回复',
                style: TextStyle(fontSize: 12, height: 1.5, color: Color(0xff616772))),
            ),
          )),
        ),
      Expanded(child: messages.isEmpty ? _emptyConversation(bot) : _readingColumn(ChatTimeline(
        key: ValueKey(bot.id),
        messages: messages,
        readingPosition: draft.reading,
        targetId: target,
        navigation: draft.navigation,
        buildMessage: (context, message) => _messageTile(bot, draft, cards, message),
      ))),
      if (approvals.isNotEmpty)
        ConstrainedBox(
          constraints: const BoxConstraints(maxHeight: 180),
          child: ListView.builder(
            shrinkWrap: true,
            itemCount: approvals.length,
            itemBuilder: (context, index) => _approvalCard(approvals[index]),
          ),
        ),
      _readingColumn(Padding(
        padding: const EdgeInsets.fromLTRB(20, 8, 20, 16),
        child: DropTarget(
          onDragEntered: (_) => setState(() => _dropping = true),
          onDragExited: (_) => setState(() => _dropping = false),
          onDragDone: (drop) {
            setState(() => _dropping = false);
            unawaited(_attach(draft, drop.files.map((file) => file.path)));
          },
          child: DecoratedBox(
            decoration: BoxDecoration(
              color: _dropping ? const Color(0xffe6eafb) : null,
              borderRadius: BorderRadius.circular(14),
            ),
            child: Composer(
              key: ValueKey(bot.id),
              control: draft.text,
              focusNode: draft.focus,
              reference: draft.reference,
              attachments: [for (final entry in draft.attachments)
                ComposerAttachment(entry.attachment.id, entry.attachment.name,
                  preview: entry.preview, onPreview: () => _openAttachment(entry.attachment))],
              onClearReference: () => setState(draft.forgetReference),
              onRemoveAttachment: (id) => setState(() => draft.attachments.removeWhere((entry) => entry.attachment.id == id)),
              onBrowse: () => _browse(draft),
              onPasteImage: () => _pasteImage(draft),
              onSend: () => _send(bot, draft),
            ),
          ),
        ),
      )),
    ]);
  }

  Future<void> _openAttachment(Attachment attachment) => showDialog<void>(
    context: context,
    builder: (context) => AlertDialog(
      title: Text(attachment.name),
      content: SizedBox(
        width: 480,
        child: ConstrainedBox(
          constraints: const BoxConstraints(maxHeight: 380),
          child: SingleChildScrollView(
            child: attachment.mimeType.startsWith('image/')
                ? Image.file(File(attachment.path), fit: BoxFit.contain,
                    errorBuilder: (_, _, _) => const Text('无法显示这张图片。'))
                : _AttachmentTextPreview(attachment: attachment),
          ),
        ),
      ),
      actions: [TextButton(onPressed: () => Navigator.pop(context), child: const Text('关闭'))],
    ),
  );
}

class _AttachmentTextPreview extends StatefulWidget {
  const _AttachmentTextPreview({required this.attachment});

  final Attachment attachment;

  @override
  State<_AttachmentTextPreview> createState() => _AttachmentTextPreviewState();
}

class _AttachmentTextPreviewState extends State<_AttachmentTextPreview> {
  late final _preview = _readPreview(widget.attachment);

  static Future<String?> _readPreview(Attachment attachment) async {
    const limit = 64 * 1024;
    final file = await File(attachment.path).open();
    try {
      // At most three additional bytes can finish a scalar started in the preview.
      final bytes = await file.read(limit + 3);
      final partial = bytes.length > limit;
      try {
        final end = partial ? _completeUtf8PrefixEnd(bytes, limit) : bytes.length;
        final prefix = Uint8List.sublistView(bytes, 0, end);
        if (prefix.contains(0)) return null;
        final text = utf8.decode(prefix);
        return partial ? '$text\n\n（仅预览前 64 KiB）' : text;
      } on FormatException {
        return null;
      }
    } finally {
      await file.close();
    }
  }

  // Trim only a valid scalar that the byte budget would split.
  // The bounded lookahead distinguishes it from a malformed sequence at EOF.
  static int _completeUtf8PrefixEnd(Uint8List bytes, int end) {
    var leadIndex = end - 1;
    while (end - leadIndex < 4 && (bytes[leadIndex] & 0xc0) == 0x80) {
      leadIndex--;
    }
    final lead = bytes[leadIndex];
    final width = switch (lead) {
      >= 0xc2 && <= 0xdf => 2,
      >= 0xe0 && <= 0xef => 3,
      >= 0xf0 && <= 0xf4 => 4,
      _ => 1,
    };
    final present = end - leadIndex;
    if (present >= width) return end;
    final scalarEnd = leadIndex + width;
    if (scalarEnd > bytes.length) return end;
    utf8.decode(Uint8List.sublistView(bytes, leadIndex, scalarEnd));
    return leadIndex;
  }

  @override
  Widget build(BuildContext context) {
    final attachment = widget.attachment;
    return Column(crossAxisAlignment: CrossAxisAlignment.start, children: [
      SelectableText('${attachment.mimeType} · ${attachment.size} 字节'),
      const SizedBox(height: 12),
      FutureBuilder<String?>(
        future: _preview,
        builder: (context, snapshot) {
          if (snapshot.connectionState != ConnectionState.done) return const LinearProgressIndicator();
          if (snapshot.hasError) return const Text('无法读取此附件。');
          final text = snapshot.data;
          if (text == null) return const Text('此文件不支持文本预览。');
          if (text.isEmpty) return const Text('这是一个空文件。');
          return SelectableText(text, style: const TextStyle(fontFamily: 'monospace'));
        },
      ),
    ]);
  }
}
