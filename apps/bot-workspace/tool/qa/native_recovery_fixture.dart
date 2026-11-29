// Windows installer QA fixture: seeds a reviewed delivery, not a crash outcome.
// Run `dart run tool/qa/native_recovery_fixture.dart` in the app directory.
// Then start the isolated installed app with BOT_WORKSPACE_DATA_DIR set to
// the returned appData. Use only that app window and process for the actual
// Apply/interrupt/restart/reconcile. Delete the printed temp root afterward.
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:bot_workspace/core/workspace_delivery.dart';
import 'package:bot_workspace/core/workspace_models.dart';
import 'package:bot_workspace/core/workspace_store.dart';
import 'package:path/path.dart' as p;

Future<void> main() async {
  if (!Platform.isWindows) throw StateError('Windows installer fixture only');
  final root = await Directory.systemTemp.createTemp('bot-workspace-native-journal-');
  final data = await Directory(p.join(root.path, 'app-data')).create();
  final source = await Directory(p.join(root.path, 'project')).create();
  for (var dir = source; dir.path != dir.parent.path; dir = dir.parent) {
    if (FileSystemEntity.typeSync(p.join(dir.path, '.git'), followLinks: false) !=
        FileSystemEntityType.notFound) {
      throw StateError('Fixture is not independent from Git');
    }
  }
  await File(p.join(source.path, 'modified.txt')).writeAsString('old modified\n');
  await File(p.join(source.path, 'obsolete.txt')).writeAsString('obsolete\n');
  await File(p.join(source.path, 'stable.txt')).writeAsString('stable\n');

  const bot = Bot(id: 'supervisor', name: '主管', persona: '合成验收，不运行模型', projectId: 'qa-project');
  const item = WorkItem(
    id: 'qa-native-interruption', title: 'QA 原生应用中断',
    originBotId: 'supervisor', ownerBotId: 'supervisor', projectId: 'qa-project',
    status: WorkStatus.completed, authorization: WorkAuthorization.implementation,
  );
  final project = Project(id: 'qa-project', name: 'QA 合成普通目录', path: source.path);
  final bridge = WorkspaceDelivery(data);
  final copy = await bridge.createCopy(item.id, source.path);
  final staged = File(p.join(copy.path, 'added.bin')).openSync(mode: FileMode.write);
  try {
    final chunk = Uint8List(64 * 1024)..fillRange(0, 64 * 1024, 0x51);
    for (var i = 0; i < 2048; i++) {
      staged.writeFromSync(chunk);
    }
    staged.flushSync();
  } finally {
    staged.closeSync();
  }
  await File(p.join(copy.path, 'modified.txt')).writeAsString('new modified\n');
  await File(p.join(copy.path, 'obsolete.txt')).delete();
  final delivery = await bridge.stage(item, summary: 'QA 原生应用中断：删除、新增、修改', verification: ['QA 合成固定字节']);
  final message = ChatMessage(
    id: 'qa-native-interruption-message', botId: bot.id, author: MessageAuthor.system,
    text: delivery.summary, createdAt: DateTime.now().toUtc(),
    status: MessageStatus.delivered, itemId: item.id, deliveryId: delivery.id,
  );
  final store = WorkspaceStore.open(p.join(data.path, 'workspace.sqlite3'));
  try {
    store.put('bot', bot.id, bot.toJson());
    store.put('project', project.id, project.toJson());
    store.put('item', item.id, item.copyWith(copyPath: copy.path).toJson());
    store.put('delivery', delivery.id, delivery.toJson());
    store.put('message', message.id, message.toJson(), ownerId: bot.id, searchText: message.text);
  } finally {
    store.close();
  }
  // Skip unrelated first-run setup. No credential exists and no model is called.
  await File(p.join(data.path, 'model.json')).writeAsString(jsonEncode({
    'provider': 'openai', 'model': 'gpt-4o-mini', 'authSource': 'workspace',
  }));
  stdout.writeln(jsonEncode({
    'root': root.path, 'appData': data.path, 'source': source.path,
    'journal': p.join(copy.parent.path, 'application.json'),
  }));
}
