import 'dart:io';

import 'package:bot_workspace/core/workspace_store.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:sqlite3/sqlite3.dart';

Directory _tempDir() {
  final dir = Directory.systemTemp.createTempSync('workspace_store_test_');
  addTearDown(() {
    if (dir.existsSync()) dir.deleteSync(recursive: true);
  });
  return dir;
}

void main() {
  test('disk store persists records, schema version and WAL across reopen', () {
    final path = '${_tempDir().path}/workspace.sqlite';
    final first = WorkspaceStore.open(path);
    first.put(
      'message',
      'm1',
      <String, dynamic>{'label': 'hello', 'attempt': 1},
      searchText: 'Hello World',
      ownerId: 'bot-a',
    );
    first.close();

    final reopened = WorkspaceStore.open(path);
    addTearDown(reopened.close);
    expect(reopened.get('message', 'm1'), <String, dynamic>{
      'label': 'hello',
      'attempt': 1,
    });
    expect(reopened.all('message'), hasLength(1));

    final probe = sqlite3.open(path);
    addTearDown(probe.close);
    var version = 0;
    for (final row in probe.select('PRAGMA user_version')) {
      version = row[0] as int;
    }
    expect(version, WorkspaceStore.schemaVersion);
    String? journalMode;
    for (final row in probe.select('PRAGMA journal_mode')) {
      journalMode = row[0] as String;
    }
    expect(journalMode, 'wal');
  });

  test('rejects an unknown schema version', () {
    final path = '${_tempDir().path}/workspace.sqlite';
    WorkspaceStore.open(path).close();
    final db = sqlite3.open(path);
    db.execute('PRAGMA user_version = 99');
    db.close();

    expect(() => WorkspaceStore.open(path), throwsStateError);
  });

  test('search is literal, case-insensitive and owner-filtered', () {
    final store = WorkspaceStore.memory();
    addTearDown(store.close);
    store.put('message', 'a', <String, dynamic>{'label': 'percent'},
        searchText: '50% off');
    store.put('message', 'b', <String, dynamic>{'label': 'underscore'},
        searchText: 'under_score');
    store.put('message', 'c', <String, dynamic>{'label': 'backslash'},
        searchText: r'back\slash');
    store.put('message', 'd', <String, dynamic>{'label': 'mixed'},
        searchText: 'Mixed Case');
    store.put('message', 'e', <String, dynamic>{'label': 'owned'},
        searchText: 'shared text', ownerId: 'owner-1');
    store.put('message', 'f', <String, dynamic>{'label': 'other'},
        searchText: 'shared text', ownerId: 'owner-2');

    List<String> labels(String query, {String? ownerId}) => store
        .search('message', query, ownerId: ownerId)
        .map((record) => record['label'] as String)
        .toList();

    expect(labels('%'), <String>['percent']);
    expect(labels('_'), <String>['underscore']);
    expect(labels(r'\'), <String>['backslash']);
    expect(labels('mIx'), <String>['mixed']);
    expect(labels('SHARED'), <String>['owned', 'other']);
    expect(labels('shared', ownerId: 'owner-1'), <String>['owned']);
    expect(labels('share', ownerId: 'missing'), isEmpty);
    expect(labels(''), <String>['percent', 'underscore', 'backslash', 'mixed',
        'owned', 'other']);
  });

  test('unindexed records leave nullable SQL columns null', () {
    final path = '${_tempDir().path}/workspace.sqlite';
    final store = WorkspaceStore.open(path);
    store.put('message', 'plain', <String, dynamic>{'label': 'plain'});
    store.put('message', 'indexed', <String, dynamic>{'label': 'indexed'},
        searchText: 'Needle', ownerId: 'owner-1');
    store.close();

    final db = sqlite3.open(path);
    addTearDown(db.close);
    final rows = db.select(
      'SELECT id, search_key, owner_id FROM workspace_records ORDER BY seq ASC',
    ).toList();
    expect(rows.first['id'], 'plain');
    expect(rows.first['search_key'], isNull);
    expect(rows.first['owner_id'], isNull);
    expect(rows.last['search_key'], 'needle');
    expect(rows.last['owner_id'], 'owner-1');
  });

  test('updates keep insert order; nested rollback is failure-safe', () {
    final store = WorkspaceStore.memory();
    addTearDown(store.close);
    store.put('message', 'a', <String, dynamic>{'label': 'a'});
    store.put('message', 'b', <String, dynamic>{'label': 'b'});
    store.put('message', 'c', <String, dynamic>{'label': 'c'});
    store.put('message', 'b', <String, dynamic>{'label': 'B updated'});

    List<String> labels() => store
        .all('message')
        .map((record) => record['label'] as String)
        .toList();
    expect(labels(), <String>['a', 'B updated', 'c']);

    store.transaction(() {
      store.put('message', 'outer', <String, dynamic>{'label': 'outer'});
      expect(
        () => store.transaction(() {
          store.put('message', 'inner', <String, dynamic>{'label': 'inner'});
          throw StateError('inner failure');
        }),
        throwsStateError,
      );
      expect(store.get('message', 'inner'), isNull);
      store.put('message', 'outer2', <String, dynamic>{'label': 'outer2'});
    });
    expect(store.get('message', 'outer')?['label'], 'outer');
    expect(store.get('message', 'outer2')?['label'], 'outer2');
    expect(store.get('message', 'inner'), isNull);

    expect(
      () => store.transaction(() {
        store.put('message', 'doomed', <String, dynamic>{'label': 'doomed'});
        throw StateError('outer failure');
      }),
      throwsStateError,
    );
    expect(store.get('message', 'doomed'), isNull);
    expect(labels(), <String>['a', 'B updated', 'c', 'outer', 'outer2']);

    store.delete('message', 'b');
    expect(store.get('message', 'b'), isNull);
    expect(labels(), <String>['a', 'c', 'outer', 'outer2']);
  });
}
