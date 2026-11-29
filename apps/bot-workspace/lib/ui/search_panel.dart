import 'package:flutter/material.dart';

/// 可搜索的范围：长期 Bot（消息）或项目（决定）。id 是稳定的宿主标识。
class SearchScope {
  const SearchScope({required this.id, required this.title});

  final String id;
  final String title;
}

/// 一条搜索结果。[botId] 与 [messageId] 指向原话，不用屏幕位置定位。
/// [id] 为宿主提供的稳定结果标识；缺省时用 botId:messageId 作列表键。
class SearchHit {
  const SearchHit({
    this.id,
    required this.botId,
    required this.messageId,
    required this.title,
    required this.excerpt,
  });

  final String? id;
  final String botId;
  final String messageId;
  final String title;
  final String excerpt;
}

/// 本地关键词搜索面板：可按 Bot 找消息、按项目找决定。
///
/// [onSearch] 的空 [String] 表示查询为空，不应发起搜索；筛选参数为 null 表示不限。
/// 点选结果只把 [SearchHit] 原样交给 [onOpen]，由宿主定位原话及上下文。
class SearchPanel extends StatefulWidget {
  const SearchPanel({
    super.key,
    required this.bots,
    required this.projects,
    required this.onSearch,
    required this.onOpen,
  });

  final List<SearchScope> bots;
  final List<SearchScope> projects;
  final Future<List<SearchHit>> Function(
    String query,
    String? botId,
    String? projectId,
  ) onSearch;
  final ValueChanged<SearchHit> onOpen;

  @override
  State<SearchPanel> createState() => _SearchPanelState();
}

class _SearchPanelState extends State<SearchPanel> {
  final _controller = TextEditingController();

  String _query = '';
  String? _botId;
  String? _projectId;
  int _request = 0;
  bool _loading = false;
  String? _error;
  List<SearchHit> _hits = const [];

  @override
  void dispose() {
    _controller.dispose();
    super.dispose();
  }

  void _onQueryChanged(String value) {
    final query = value.trim();
    setState(() => _query = query);
    _refresh();
  }

  void _refresh() {
    if (_query.isEmpty) {
      // 作废尚未返回的请求，避免空查询后旧结果回填。
      _request++;
      setState(() {
        _hits = const [];
        _error = null;
        _loading = false;
      });
      return;
    }
    _runSearch();
  }

  Future<void> _runSearch() async {
    if (_query.isEmpty) return;
    final request = ++_request;
    setState(() {
      _loading = true;
      _error = null;
      _hits = const [];
    });
    List<SearchHit> results;
    try {
      results = await widget.onSearch(_query, _botId, _projectId);
    } catch (error) {
      if (!mounted || request != _request) return;
      setState(() {
        _loading = false;
        _error = '搜索失败：${_describeError(error)}';
      });
      return;
    }
    if (!mounted || request != _request) return;
    setState(() {
      _loading = false;
      _hits = results;
    });
  }

  String _describeError(Object error) {
    final text = error.toString().trim();
    return text.isEmpty ? '请稍后重试。' : text;
  }

  String _hitKey(SearchHit hit) {
    final id = hit.id;
    return id != null && id.isNotEmpty ? id : '${hit.botId}:${hit.messageId}';
  }

  void _clearQuery() {
    _controller.clear();
    _onQueryChanged('');
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);

    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(16, 16, 16, 8),
          child: TextField(
            controller: _controller,
            textInputAction: TextInputAction.search,
            onChanged: _onQueryChanged,
            onSubmitted: (_) => _runSearch(),
            decoration: InputDecoration(
              labelText: '搜索消息与项目决定',
              hintText: '输入关键词',
              prefixIcon: const Icon(Icons.search),
              suffixIcon: _controller.text.isEmpty
                  ? null
                  : IconButton(
                      tooltip: '清空搜索',
                      icon: const Icon(Icons.close),
                      onPressed: _clearQuery,
                    ),
              border: const OutlineInputBorder(),
            ),
          ),
        ),
        Padding(
          padding: const EdgeInsets.symmetric(horizontal: 16, vertical: 8),
          child: Wrap(
            spacing: 12,
            runSpacing: 8,
            children: [
              SizedBox(
                width: 190,
                child: InputDecorator(
                  decoration: const InputDecoration(
                    labelText: 'Bot 消息',
                    border: OutlineInputBorder(),
                  ),
                  child: DropdownButton<String?>(
                    value: _botId,
                    hint: const Text('全部 Bot'),
                    isExpanded: true,
                    isDense: true,
                    underline: const SizedBox.shrink(),
                    items: [
                      const DropdownMenuItem<String?>(
                        value: null,
                        child: Text('全部 Bot'),
                      ),
                      for (final scope in widget.bots)
                        DropdownMenuItem<String?>(
                          value: scope.id,
                          child: Text(
                            scope.title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                          ),
                        ),
                    ],
                    onChanged: (value) {
                      setState(() => _botId = value);
                      _refresh();
                    },
                  ),
                ),
              ),
              SizedBox(
                width: 190,
                child: InputDecorator(
                  decoration: const InputDecoration(
                    labelText: '项目决定',
                    border: OutlineInputBorder(),
                  ),
                  child: DropdownButton<String?>(
                    value: _projectId,
                    hint: const Text('全部项目'),
                    isExpanded: true,
                    isDense: true,
                    underline: const SizedBox.shrink(),
                    items: [
                      const DropdownMenuItem<String?>(
                        value: null,
                        child: Text('全部项目'),
                      ),
                      for (final scope in widget.projects)
                        DropdownMenuItem<String?>(
                          value: scope.id,
                          child: Text(
                            scope.title,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                          ),
                        ),
                    ],
                    onChanged: (value) {
                      setState(() => _projectId = value);
                      _refresh();
                    },
                  ),
                ),
              ),
            ],
          ),
        ),
        Expanded(child: _buildResults(theme)),
      ],
    );
  }

  Widget _buildResults(ThemeData theme) {
    if (_loading) {
      return const Center(
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            CircularProgressIndicator(),
            SizedBox(height: 12),
            Text('正在搜索…'),
          ],
        ),
      );
    }
    if (_error != null) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Column(
            mainAxisSize: MainAxisSize.min,
            children: [
              Icon(Icons.error_outline, color: theme.colorScheme.error),
              const SizedBox(height: 12),
              Text(
                _error!,
                textAlign: TextAlign.center,
                style: TextStyle(color: theme.colorScheme.error),
              ),
              const SizedBox(height: 12),
              OutlinedButton(
                onPressed: _runSearch,
                child: const Text('重试'),
              ),
            ],
          ),
        ),
      );
    }
    if (_query.isEmpty) {
      return const Center(
        child: Padding(
          padding: EdgeInsets.all(24),
          child: Text(
            '输入关键词，可按 Bot 查找消息，或按项目查找决定。',
            textAlign: TextAlign.center,
          ),
        ),
      );
    }
    if (_hits.isEmpty) {
      return Center(
        child: Padding(
          padding: const EdgeInsets.all(24),
          child: Text('没有找到与“$_query”匹配的内容。', textAlign: TextAlign.center),
        ),
      );
    }

    return ListView.builder(
      padding: const EdgeInsets.symmetric(horizontal: 8, vertical: 4),
      itemCount: _hits.length,
      itemBuilder: (context, index) {
        final hit = _hits[index];
        String? botTitle;
        for (final scope in widget.bots) {
          if (scope.id == hit.botId) {
            botTitle = scope.title;
            break;
          }
        }
        return ListTile(
          key: ValueKey<String>(_hitKey(hit)),
          leading: const Icon(Icons.chat_bubble_outline),
          title: Text(
            hit.title,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
          ),
          subtitle: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Text(
                hit.excerpt,
                maxLines: 2,
                overflow: TextOverflow.ellipsis,
              ),
              if (botTitle != null)
                Text(
                  '来自 $botTitle',
                  style: theme.textTheme.bodySmall?.copyWith(
                    color: theme.colorScheme.onSurfaceVariant,
                  ),
                ),
            ],
          ),
          isThreeLine: botTitle != null,
          trailing: Tooltip(
            message: '定位到原话',
            child: Icon(Icons.open_in_new, size: 18, color: theme.hintColor),
          ),
          onTap: () => widget.onOpen(hit),
        );
      },
    );
  }
}
