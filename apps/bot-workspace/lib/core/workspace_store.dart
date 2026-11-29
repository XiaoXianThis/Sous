import 'dart:convert';
import 'dart:io';

import 'package:sqlite3/sqlite3.dart';

/// A schema-free, SQLite-backed record store.
///
/// The store knows nothing about product semantics or credentials: callers
/// persist JSON-safe maps and decide which fields belong in [searchText] or
/// [ownerId]. Domain actions and authorization belong to the controller.
class WorkspaceStore {
  static const int schemaVersion = 1;
  static const int _busyTimeoutMs = 5000;

  final Database _db;
  int _savepointCounter = 0;
  bool _closed = false;

  WorkspaceStore._(this._db, {required bool disk}) {
    _db.execute('PRAGMA busy_timeout = $_busyTimeoutMs');
    if (disk) {
      // WAL must be configured outside a transaction and persists in the file.
      _db.select('PRAGMA journal_mode = WAL');
    }
    _initialize();
  }

  /// Opens (and, on first use, initializes) a disk-backed store at [path].
  factory WorkspaceStore.open(String path) {
    if (path == ':memory:') return WorkspaceStore.memory();
    File(path).parent.createSync(recursive: true);
    final db = sqlite3.open(path);
    try {
      return WorkspaceStore._(db, disk: true);
    } catch (_) {
      db.close();
      rethrow;
    }
  }

  /// Creates an isolated in-memory store.
  factory WorkspaceStore.memory() {
    final db = sqlite3.open(':memory:');
    try {
      return WorkspaceStore._(db, disk: false);
    } catch (_) {
      db.close();
      rethrow;
    }
  }

  void _initialize() {
    final version = _readSchemaVersion();
    if (version == 0) {
      transaction(() {
        _db.execute('''
          CREATE TABLE IF NOT EXISTS workspace_records (
            seq INTEGER PRIMARY KEY AUTOINCREMENT,
            kind TEXT NOT NULL,
            id TEXT NOT NULL,
            body TEXT NOT NULL,
            search_key TEXT,
            owner_id TEXT,
            UNIQUE (kind, id)
          )
        ''');
        _db.execute(
          'CREATE INDEX IF NOT EXISTS workspace_records_kind_seq '
          'ON workspace_records (kind, seq)',
        );
        _db.execute(
          'CREATE INDEX IF NOT EXISTS workspace_records_owner_seq '
          'ON workspace_records (kind, owner_id, seq)',
        );
        _db.execute(
          'CREATE INDEX IF NOT EXISTS workspace_records_search_key '
          'ON workspace_records (kind, search_key)',
        );
        _db.execute('PRAGMA user_version = $schemaVersion');
      });
    } else if (version != schemaVersion) {
      throw StateError(
        'Unsupported workspace schema version $version; '
        'expected $schemaVersion.',
      );
    }
  }

  int _readSchemaVersion() {
    var version = 0;
    for (final row in _db.select('PRAGMA user_version')) {
      version = row[0] as int;
    }
    return version;
  }

  /// Runs [action] atomically. Nested calls use savepoints, so a failed inner
  /// transaction discards only its own writes and leaves the outer one usable.
  void transaction(void Function() action) {
    _requireOpen();
    final name = 'workspace_savepoint_${++_savepointCounter}';
    _db.execute('SAVEPOINT $name');
    try {
      action();
      _db.execute('RELEASE SAVEPOINT $name');
    } catch (error, stackTrace) {
      try {
        _db.execute('ROLLBACK TO SAVEPOINT $name');
      } catch (_) {
        // Keep the original failure as the primary error.
      }
      try {
        _db.execute('RELEASE SAVEPOINT $name');
      } catch (_) {
        // The rollback-to may already have released it.
      }
      Error.throwWithStackTrace(error, stackTrace);
    }
  }

  /// Inserts or replaces one record, keeping its original insertion order.
  ///
  /// [searchText] and [ownerId] are optional SQL-side metadata; when omitted,
  /// their columns stay NULL. Search text is materialized in lower case.
  void put(
    String kind,
    String id,
    Map<String, dynamic> record, {
    String? searchText,
    String? ownerId,
  }) {
    _requireOpen();
    _db.execute(
      '''
      INSERT INTO workspace_records (kind, id, body, search_key, owner_id)
      VALUES (?, ?, ?, ?, ?)
      ON CONFLICT(kind, id) DO UPDATE SET
        body = excluded.body,
        search_key = excluded.search_key,
        owner_id = excluded.owner_id
      ''',
      [kind, id, jsonEncode(record), searchText?.toLowerCase(), ownerId],
    );
  }

  /// Returns one record, or `null` when it does not exist.
  Map<String, dynamic>? get(String kind, String id) {
    _requireOpen();
    for (final row in _db.select(
      'SELECT body FROM workspace_records WHERE kind = ? AND id = ?',
      [kind, id],
    )) {
      return _decode(row[0] as String);
    }
    return null;
  }

  /// Returns all records of [kind] in first-insertion order.
  List<Map<String, dynamic>> all(String kind) {
    _requireOpen();
    final result = <Map<String, dynamic>>[];
    for (final row in _db.select(
      'SELECT body FROM workspace_records WHERE kind = ? ORDER BY seq ASC',
      [kind],
    )) {
      result.add(_decode(row[0] as String));
    }
    return result;
  }

  /// Literal, case-insensitive substring search over materialized search text.
  ///
  /// [query] is treated as plain text: `%`, `_` and `\` never act as wildcards.
  /// An empty [query] matches all records of [kind]. Providing [ownerId]
  /// restricts results to that owner; omitting it does not filter by owner.
  List<Map<String, dynamic>> search(
    String kind,
    String query, {
    String? ownerId,
  }) {
    _requireOpen();
    final conditions = <String>['kind = ?'];
    final parameters = <Object?>[kind];
    if (ownerId != null) {
      conditions.add('owner_id = ?');
      parameters.add(ownerId);
    }
    if (query.isNotEmpty) {
      conditions.add('instr(search_key, ?) > 0');
      parameters.add(query.toLowerCase());
    }
    final result = <Map<String, dynamic>>[];
    for (final row in _db.select(
      'SELECT body FROM workspace_records '
      'WHERE ${conditions.join(' AND ')} ORDER BY seq ASC',
      parameters,
    )) {
      result.add(_decode(row[0] as String));
    }
    return result;
  }

  /// Returns up to eight completed assistant replies from [botId]'s workspace.
  ///
  /// Only messages authored by [authorBotId] with `status = 'complete'` are
  /// considered, and [itemId] is matched exactly: `null` selects records with
  /// no `itemId` in their JSON body. Results are ordered newest first. All
  /// filtering, ordering and limiting happens in SQL, so the full chat history
  /// is never decoded.
  List<Map<String, dynamic>> recentCompletedReplies({
    required String botId,
    required String authorBotId,
    required String? itemId,
  }) {
    _requireOpen();
    final result = <Map<String, dynamic>>[];
    for (final row in _db.select(
      'SELECT body FROM workspace_records '
      "WHERE kind = 'message' AND owner_id = ? "
      "AND json_extract(body, '\$.author') = 'bot' "
      "AND json_extract(body, '\$.authorBotId') = ? "
      "AND json_extract(body, '\$.status') = 'complete' "
      "AND json_extract(body, '\$.itemId') IS ? "
      'ORDER BY seq DESC LIMIT 8',
      [botId, authorBotId, itemId],
    )) {
      result.add(_decode(row[0] as String));
    }
    return result;
  }

  /// Removes one record; used for controller-owned technical state.
  void delete(String kind, String id) {
    _requireOpen();
    _db.execute('DELETE FROM workspace_records WHERE kind = ? AND id = ?', [
      kind,
      id,
    ]);
  }

  void close() {
    if (_closed) return;
    _db.close();
    _closed = true;
  }

  void _requireOpen() {
    if (_closed) throw StateError('WorkspaceStore is closed');
  }

  Map<String, dynamic> _decode(String body) {
    final decoded = jsonDecode(body);
    if (decoded is Map) return Map<String, dynamic>.from(decoded);
    throw StateError('Workspace record is not a JSON object: $body');
  }
}
