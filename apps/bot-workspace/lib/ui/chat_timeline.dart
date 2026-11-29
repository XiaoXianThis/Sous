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
    final grew = current.length > old.length;
    final changed = grew ||
        (old.isNotEmpty &&
            (current.last.id != old.last.id ||
                current.last.text != old.last.text ||
                current.last.status != old.last.status));
    if (!changed) return;
    if (widget.readingPosition.atEnd) {
      _followEnd();
    } else {
      _historyUpdate.value = true;
    }
  }

  void _savePosition() {
    final visible = _positions.itemPositions.value;
    if (visible.isEmpty || _explicitNavigation) return;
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

  void _followEnd() {
    if (_followScheduled) return;
    _followScheduled = true;
    WidgetsBinding.instance.addPostFrameCallback((_) {
      _followScheduled = false;
      if (!mounted || _explicitNavigation || !_scroll.isAttached) return;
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
            padding: const EdgeInsets.fromLTRB(20, 12, 20, 0),
            itemBuilder: (context, index) {
              if (index == widget.messages.length) {
                return const SizedBox(height: 12);
              }
              final message = widget.messages[index];
              return KeyedSubtree(
                key: ValueKey(message.id),
                child: widget.buildMessage(context, message),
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
                      onPressed: _followEnd,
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
