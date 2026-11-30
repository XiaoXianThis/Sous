import 'package:flutter/material.dart';
import 'package:scrollable_positioned_list/scrollable_positioned_list.dart';

import '../core/workspace_models.dart';

class ChatReadingPosition {
  bool atEnd = true;
  String? messageId;
  double alignment = 0;
}

class ChatTimeline extends StatefulWidget {
  const ChatTimeline({
    super.key,
    required this.messages,
    required this.readingPosition,
    required this.buildMessage,
    this.targetId,
    this.navigation = 0,
  });

  final List<ChatMessage> messages;
  final ChatReadingPosition readingPosition;
  final Widget Function(BuildContext, ChatMessage) buildMessage;
  final String? targetId;
  final int navigation;

  @override
  State<ChatTimeline> createState() => _ChatTimelineState();
}

class _ChatTimelineState extends State<ChatTimeline> {
  final _scroll = ItemScrollController();
  final _positions = ItemPositionsListener.create();
  final _historyUpdate = ValueNotifier<bool>(false);
  bool _explicitNavigation = false;
  bool _followScheduled = false;
  bool _restoringHistory = false;
  late int _initialIndex;
  late double _initialAlignment;

  @override
  void initState() {
    super.initState();
    final reading = widget.readingPosition;
    final anchor = _indexOf(widget.targetId ?? reading.messageId);
    if (widget.targetId != null && anchor >= 0) {
      _initialIndex = anchor;
      _initialAlignment = 0.06;
    } else if (!reading.atEnd && anchor >= 0) {
      _initialIndex = anchor;
      _initialAlignment = reading.alignment;
    } else {
      _initialIndex = widget.messages.length;
      _initialAlignment = 0.98;
    }
    _positions.itemPositions.addListener(_savePosition);
  }

  int _indexOf(String? id) => id == null
      ? -1
      : widget.messages.indexWhere((message) => message.id == id);

  @override
  void didUpdateWidget(ChatTimeline oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.navigation != oldWidget.navigation) {
      final targetId = widget.targetId;
      if (_indexOf(targetId) >= 0) {
        _explicitNavigation = true;
        _restoringHistory = false;
        WidgetsBinding.instance.addPostFrameCallback((_) {
          if (!mounted) return;
          final target = _indexOf(targetId);
          if (_scroll.isAttached && target >= 0) {
            _scroll.jumpTo(index: target, alignment: 0.06);
          }
          _explicitNavigation = false;
        });
        return;
      }
    }
    final old = oldWidget.messages;
    final current = widget.messages;
    if (current.isEmpty) return;
    var changed = current.length != old.length;
    // When a user sends again while a Bot is streaming, the growing reply is
    // no longer necessarily the last row.
    for (var index = current.length - 1; !changed && index >= 0; index--) {
      changed = old[index] != current[index];
    }
    if (!changed) return;
    if (widget.readingPosition.atEnd) {
      _followEnd();
    } else {
      _historyUpdate.value = true;
      _restoreHistoryAnchor();
    }
  }

  void _restoreHistoryAnchor() {
    final reading = widget.readingPosition;
    final id = reading.messageId;
    final alignment = reading.alignment;
    if (id == null || _restoringHistory || _explicitNavigation || _followScheduled) return;
    final navigation = widget.navigation;
    _restoringHistory = true;
    // The positioned list is centred on its last jump target. When a newer
    // row above that centre grows, older rows can otherwise move underneath
    // the reader. Compare geometry after layout before moving anything.
    WidgetsBinding.instance.endOfFrame.then((_) {
      if (!mounted || !_restoringHistory || navigation != widget.navigation) return;
      _restoringHistory = false;
      if (_explicitNavigation || !_scroll.isAttached) return;
      final index = _indexOf(id);
      if (index < 0) return;
      final position = _positions.itemPositions.value
          .where((position) => position.index == index).firstOrNull;
      if (position == null || (position.itemLeadingEdge - alignment).abs() > 0.002) {
        _scroll.jumpTo(index: index, alignment: alignment);
      } else {
        _savePosition();
      }
    });
  }

  void _savePosition() {
    final visible = _positions.itemPositions.value;
    if (visible.isEmpty || _explicitNavigation || _restoringHistory) return;
    final reading = widget.readingPosition;
    final end = widget.messages.length;
    ItemPosition? first;
    ItemPosition? partial;
    var atEnd = false;
    for (final position in visible) {
      if (position.itemTrailingEdge <= 0 || position.itemLeadingEdge >= 1) {
        continue;
      }
      if (position.index == end) {
        atEnd = true;
      } else if (position.index < end) {
        if (partial == null || position.index < partial.index) partial = position;
        if (position.itemLeadingEdge >= 0 &&
            (first == null || position.index < first.index)) {
          first = position;
        }
      }
    }
    reading.atEnd = atEnd;
    if (atEnd) _historyUpdate.value = false;
    final anchor = first ?? partial;
    if (anchor != null) {
      reading.messageId = widget.messages[anchor.index].id;
      reading.alignment = anchor.itemLeadingEdge.clamp(0.0, 1.0).toDouble();
    }
  }

  void _followEnd({bool explicit = false}) {
    _restoringHistory = false;
    if (_followScheduled) return;
    _followScheduled = true;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _followScheduled = false;
      if (!mounted || _explicitNavigation || !_scroll.isAttached) return;
      if (!explicit && !widget.readingPosition.atEnd) {
        _historyUpdate.value = true;
        return;
      }
      _scroll.jumpTo(index: widget.messages.length, alignment: 0.98);
    });
  }

  @override
  void dispose() {
    _positions.itemPositions.removeListener(_savePosition);
    _historyUpdate.dispose();
    super.dispose();
  }

  @override
  Widget build(BuildContext context) {
    return Stack(
      children: [
        if (widget.messages.isEmpty)
          const Center(child: Text('发条消息，开始对话。')),
        Positioned.fill(
          child: ScrollablePositionedList.builder(
            initialScrollIndex: _initialIndex,
            initialAlignment: _initialAlignment,
            itemScrollController: _scroll,
            itemPositionsListener: _positions,
            itemCount: widget.messages.length + 1,
            padding: const EdgeInsets.symmetric(horizontal: 20),
            itemBuilder: (context, index) {
              if (index == widget.messages.length) {
                return const SizedBox(height: 12);
              }
              final message = widget.messages[index];
              return KeyedSubtree(
                key: ValueKey(message.id),
                child: Padding(
                  padding: EdgeInsets.only(top: index == 0 ? 12 : 0),
                  child: widget.buildMessage(context, message),
                ),
              );
            },
          ),
        ),
        Positioned(
          bottom: 8,
          left: 0,
          right: 0,
          child: ValueListenableBuilder<bool>(
            valueListenable: _historyUpdate,
            builder: (context, updated, _) => updated
                ? Center(
                    child: FilledButton.tonalIcon(
                      onPressed: () => _followEnd(explicit: true),
                      icon: const Icon(Icons.arrow_downward),
                      label: const Text('查看新内容'),
                    ),
                  )
                : const SizedBox.shrink(),
          ),
        ),
      ],
    );
  }
}
