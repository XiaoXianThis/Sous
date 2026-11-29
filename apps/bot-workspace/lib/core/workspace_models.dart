/// Immutable product records for the bot workspace.
///
/// JSON keys mirror the Dart field names, enums are persisted as `Enum.name`,
/// and every [DateTime] is stored as an ISO-8601 UTC string. No package
/// dependency is required for equality or serialization.
///
/// Source: work/specs/bot-workspace/requirements.md lines 17-36 (stable
/// identities, statuses, and evidence-bearing records).
library;

import 'dart:typed_data';

const Object _unset = Object();

enum MessageAuthor { user, bot, system }

enum MessageStatus {
  pending,
  sending,
  delivered,
  failed,
  uncertain,
  streaming,
  complete,
  interrupted,
}

enum WorkStatus {
  pending,
  running,
  awaitingDecision,
  completed,
  failed,
  stopped,
  uncertain,
}

enum WorkAuthorization { readOnly, implementation }

enum HandoffStatus {
  pending,
  dispatching,
  delivered,
  completed,
  uncertain,
}

enum ProposalStatus { pending, confirmed, rejected }

enum DeliveryStatus {
  pending,
  applying,
  applied,
  conflict,
  uncertain,
}

enum ChangeKind { added, modified, deleted }

// ---- tolerant JSON readers -------------------------------------------------

String _readString(Object? value, [String fallback = '']) =>
    value is String ? value : fallback;

int _readInt(Object? value) {
  if (value is int) return value;
  if (value is num) return value.toInt();
  if (value is String) return int.tryParse(value) ?? 0;
  return 0;
}

bool _readBool(Object? value) {
  if (value is bool) return value;
  if (value is String) return value.toLowerCase() == 'true';
  return false;
}

Map<String, dynamic> _readMap(Object? value) {
  if (value is Map<String, dynamic>) return value;
  if (value is Map) {
    return value.map((k, v) => MapEntry<String, dynamic>('$k', v));
  }
  return const <String, dynamic>{};
}

DateTime _readDate(Object? value) {
  if (value is DateTime) return value.toUtc();
  if (value is String) {
    final parsed = DateTime.tryParse(value);
    if (parsed != null) return parsed.toUtc();
  }
  return DateTime.fromMillisecondsSinceEpoch(0, isUtc: true);
}

List<String> _readStrings(Object? value) {
  if (value is! List) return const <String>[];
  return value
      .where((element) => element != null)
      .map((element) => element is String ? element : '$element')
      .toList(growable: false);
}

T _readEnum<T extends Enum>(Object? value, List<T> values, T fallback) {
  if (value is T) return value;
  if (value is String) {
    for (final candidate in values) {
      if (candidate.name == value) return candidate;
    }
  }
  return fallback;
}

/// Resolves a nullable [copyWith] argument: [_unset] means "keep old value",
/// any other value (including `null`) is an explicit replacement.
T? _copied<T extends Object>(Object? value, T? current) =>
    identical(value, _unset) ? current : value as T?;

bool _listEquals<T>(List<T> a, List<T> b) {
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}

// ---- records ---------------------------------------------------------------

class Bot {
  const Bot({
    required this.id,
    required this.name,
    required this.persona,
    this.projectId,
  });

  final String id;
  final String name;
  final String persona;
  final String? projectId;

  factory Bot.fromJson(Map<String, dynamic> json) => Bot(
        id: _readString(json['id']),
        name: _readString(json['name']),
        persona: _readString(json['persona']),
        projectId: json['projectId'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'name': name,
        'persona': persona,
        'projectId': projectId,
      };

  Bot copyWith({
    String? id,
    String? name,
    String? persona,
    Object? projectId = _unset,
  }) =>
      Bot(
        id: id ?? this.id,
        name: name ?? this.name,
        persona: persona ?? this.persona,
        projectId: _copied<String>(projectId, this.projectId),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is Bot &&
          other.id == id &&
          other.name == name &&
          other.persona == persona &&
          other.projectId == projectId;

  @override
  int get hashCode => Object.hash(id, name, persona, projectId);
}

class Project {
  const Project({
    required this.id,
    required this.name,
    required this.path,
  });

  final String id;
  final String name;
  final String path;

  factory Project.fromJson(Map<String, dynamic> json) => Project(
        id: _readString(json['id']),
        name: _readString(json['name']),
        path: _readString(json['path']),
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'name': name,
        'path': path,
      };

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is Project &&
          other.id == id &&
          other.name == name &&
          other.path == path;

  @override
  int get hashCode => Object.hash(id, name, path);
}

class Attachment {
  const Attachment({
    required this.id,
    required this.name,
    required this.path,
    required this.mimeType,
    required this.size,
  });

  final String id;
  final String name;
  final String path;
  final String mimeType;
  final int size;

  factory Attachment.fromJson(Map<String, dynamic> json) => Attachment(
        id: _readString(json['id']),
        name: _readString(json['name']),
        path: _readString(json['path']),
        mimeType: _readString(json['mimeType']),
        size: _readInt(json['size']),
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'name': name,
        'path': path,
        'mimeType': mimeType,
        'size': size,
      };

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is Attachment &&
          other.id == id &&
          other.name == name &&
          other.path == path &&
          other.mimeType == mimeType &&
          other.size == size;

  @override
  int get hashCode => Object.hash(id, name, path, mimeType, size);
}

class ChatMessage {
  const ChatMessage({
    required this.id,
    required this.botId,
    required this.author,
    this.authorBotId,
    required this.text,
    required this.createdAt,
    required this.status,
    this.replyToMessageId,
    this.replyToTaskId,
    this.itemId,
    this.attachments = const <Attachment>[],
    this.updated = false,
    this.detail,
    this.proposalId,
    this.deliveryId,
    this.decisionId,
    this.implementationRequestId,
  });

  final String id;
  final String botId;
  final MessageAuthor author;
  final String? authorBotId;
  final String text;
  final DateTime createdAt;
  final MessageStatus status;
  final String? replyToMessageId;
  final String? replyToTaskId;
  final String? itemId;
  final List<Attachment> attachments;
  final bool updated;
  final String? detail;
  final String? proposalId;
  final String? deliveryId;
  final String? decisionId;
  final String? implementationRequestId;

  factory ChatMessage.fromJson(Map<String, dynamic> json) => ChatMessage(
        id: _readString(json['id']),
        botId: _readString(json['botId']),
        author: _readEnum<MessageAuthor>(
          json['author'],
          MessageAuthor.values,
          MessageAuthor.system,
        ),
        authorBotId: json['authorBotId'] as String?,
        text: _readString(json['text']),
        createdAt: _readDate(json['createdAt']),
        status: _readEnum<MessageStatus>(
          json['status'],
          MessageStatus.values,
          MessageStatus.uncertain,
        ),
        replyToMessageId: json['replyToMessageId'] as String?,
        replyToTaskId: json['replyToTaskId'] as String?,
        itemId: json['itemId'] as String?,
        attachments: (json['attachments'] as List<dynamic>? ?? const <dynamic>[])
            .map((element) => Attachment.fromJson(_readMap(element)))
            .toList(growable: false),
        updated: _readBool(json['updated']),
        detail: json['detail'] as String?,
        proposalId: json['proposalId'] as String?,
        deliveryId: json['deliveryId'] as String?,
        decisionId: json['decisionId'] as String?,
        implementationRequestId: json['implementationRequestId'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'botId': botId,
        'author': author.name,
        'authorBotId': authorBotId,
        'text': text,
        'createdAt': createdAt.toUtc().toIso8601String(),
        'status': status.name,
        'replyToMessageId': replyToMessageId,
        'replyToTaskId': replyToTaskId,
        'itemId': itemId,
        'attachments': attachments.map((attachment) => attachment.toJson()).toList(),
        'updated': updated,
        'detail': detail,
        'proposalId': proposalId,
        'deliveryId': deliveryId,
        'decisionId': decisionId,
        'implementationRequestId': implementationRequestId,
      };

  ChatMessage copyWith({
    String? id,
    String? botId,
    MessageAuthor? author,
    Object? authorBotId = _unset,
    String? text,
    DateTime? createdAt,
    MessageStatus? status,
    Object? replyToMessageId = _unset,
    Object? replyToTaskId = _unset,
    Object? itemId = _unset,
    List<Attachment>? attachments,
    bool? updated,
    Object? detail = _unset,
    Object? proposalId = _unset,
    Object? deliveryId = _unset,
    Object? decisionId = _unset,
    Object? implementationRequestId = _unset,
  }) =>
      ChatMessage(
        id: id ?? this.id,
        botId: botId ?? this.botId,
        author: author ?? this.author,
        text: text ?? this.text,
        authorBotId: _copied<String>(authorBotId, this.authorBotId),
        createdAt: createdAt ?? this.createdAt,
        status: status ?? this.status,
        replyToMessageId: _copied<String>(replyToMessageId, this.replyToMessageId),
        replyToTaskId: _copied<String>(replyToTaskId, this.replyToTaskId),
        itemId: _copied<String>(itemId, this.itemId),
        attachments: attachments ?? this.attachments,
        updated: updated ?? this.updated,
        detail: _copied<String>(detail, this.detail),
        proposalId: _copied<String>(proposalId, this.proposalId),
        deliveryId: _copied<String>(deliveryId, this.deliveryId),
        decisionId: _copied<String>(decisionId, this.decisionId),
        implementationRequestId:
            _copied<String>(implementationRequestId, this.implementationRequestId),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is ChatMessage &&
          other.id == id &&
          other.botId == botId &&
          other.author == author &&
          other.authorBotId == authorBotId &&
          other.text == text &&
          other.createdAt == createdAt &&
          other.status == status &&
          other.replyToMessageId == replyToMessageId &&
          other.replyToTaskId == replyToTaskId &&
          other.itemId == itemId &&
          _listEquals<Attachment>(other.attachments, attachments) &&
          other.updated == updated &&
          other.detail == detail &&
          other.proposalId == proposalId &&
          other.deliveryId == deliveryId &&
          other.decisionId == decisionId &&
          other.implementationRequestId == implementationRequestId;

  @override
  int get hashCode => Object.hash(
        id,
        botId,
        author,
        authorBotId,
        text,
        createdAt,
        status,
        replyToMessageId,
        replyToTaskId,
        itemId,
        Object.hashAll(attachments),
        updated,
        detail,
        proposalId,
        deliveryId,
        decisionId,
        implementationRequestId,
      );
}

class WorkItem {
  const WorkItem({
    required this.id,
    required this.title,
    required this.originBotId,
    required this.ownerBotId,
    this.projectId,
    this.sourceMessageId,
    required this.status,
    required this.authorization,
    this.detail,
    this.copyPath,
  });

  final String id;
  final String title;
  final String originBotId;
  final String ownerBotId;
  final String? projectId;
  final String? sourceMessageId;
  final WorkStatus status;
  final WorkAuthorization authorization;
  final String? detail;
  final String? copyPath;

  factory WorkItem.fromJson(Map<String, dynamic> json) => WorkItem(
        id: _readString(json['id']),
        title: _readString(json['title']),
        originBotId: _readString(json['originBotId']),
        ownerBotId: _readString(json['ownerBotId']),
        projectId: json['projectId'] as String?,
        sourceMessageId: json['sourceMessageId'] as String?,
        status: _readEnum<WorkStatus>(
          json['status'],
          WorkStatus.values,
          WorkStatus.uncertain,
        ),
        authorization: _readEnum<WorkAuthorization>(
          json['authorization'],
          WorkAuthorization.values,
          WorkAuthorization.readOnly,
        ),
        detail: json['detail'] as String?,
        copyPath: json['copyPath'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'title': title,
        'originBotId': originBotId,
        'ownerBotId': ownerBotId,
        'projectId': projectId,
        'sourceMessageId': sourceMessageId,
        'status': status.name,
        'authorization': authorization.name,
        'detail': detail,
        'copyPath': copyPath,
      };

  WorkItem copyWith({
    String? id,
    String? title,
    String? originBotId,
    String? ownerBotId,
    Object? projectId = _unset,
    Object? sourceMessageId = _unset,
    WorkStatus? status,
    WorkAuthorization? authorization,
    Object? detail = _unset,
    Object? copyPath = _unset,
  }) =>
      WorkItem(
        id: id ?? this.id,
        title: title ?? this.title,
        originBotId: originBotId ?? this.originBotId,
        ownerBotId: ownerBotId ?? this.ownerBotId,
        projectId: _copied<String>(projectId, this.projectId),
        sourceMessageId: _copied<String>(sourceMessageId, this.sourceMessageId),
        status: status ?? this.status,
        authorization: authorization ?? this.authorization,
        detail: _copied<String>(detail, this.detail),
        copyPath: _copied<String>(copyPath, this.copyPath),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is WorkItem &&
          other.id == id &&
          other.title == title &&
          other.originBotId == originBotId &&
          other.ownerBotId == ownerBotId &&
          other.projectId == projectId &&
          other.sourceMessageId == sourceMessageId &&
          other.status == status &&
          other.authorization == authorization &&
          other.detail == detail &&
          other.copyPath == copyPath;

  @override
  int get hashCode => Object.hash(
        id,
        title,
        originBotId,
        ownerBotId,
        projectId,
        sourceMessageId,
        status,
        authorization,
        detail,
        copyPath,
      );
}

class WorkTask {
  const WorkTask({
    required this.id,
    required this.itemId,
    required this.title,
    required this.status,
    this.parentId,
    this.detail,
  });

  final String id;
  final String itemId;
  final String title;
  final WorkStatus status;
  final String? parentId;
  final String? detail;

  factory WorkTask.fromJson(Map<String, dynamic> json) => WorkTask(
        id: _readString(json['id']),
        itemId: _readString(json['itemId']),
        title: _readString(json['title']),
        status: _readEnum<WorkStatus>(
          json['status'],
          WorkStatus.values,
          WorkStatus.uncertain,
        ),
        parentId: json['parentId'] as String?,
        detail: json['detail'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'itemId': itemId,
        'title': title,
        'status': status.name,
        'parentId': parentId,
        'detail': detail,
      };

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is WorkTask &&
          other.id == id &&
          other.itemId == itemId &&
          other.title == title &&
          other.status == status &&
          other.parentId == parentId &&
          other.detail == detail;

  @override
  int get hashCode =>
      Object.hash(id, itemId, title, status, parentId, detail);
}

class Handoff {
  const Handoff({
    required this.id,
    required this.itemId,
    required this.fromBotId,
    required this.toBotId,
    required this.text,
    required this.createdAt,
    required this.status,
    this.replyToId,
    this.detail,
  });

  final String id;
  final String itemId;
  final String fromBotId;
  final String toBotId;
  final String text;
  final DateTime createdAt;
  final HandoffStatus status;
  final String? replyToId;
  final String? detail;

  factory Handoff.fromJson(Map<String, dynamic> json) => Handoff(
        id: _readString(json['id']),
        itemId: _readString(json['itemId']),
        fromBotId: _readString(json['fromBotId']),
        toBotId: _readString(json['toBotId']),
        text: _readString(json['text']),
        createdAt: _readDate(json['createdAt']),
        status: _readEnum<HandoffStatus>(
          json['status'],
          HandoffStatus.values,
          HandoffStatus.uncertain,
        ),
        replyToId: json['replyToId'] as String?,
        detail: json['detail'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'itemId': itemId,
        'fromBotId': fromBotId,
        'toBotId': toBotId,
        'text': text,
        'createdAt': createdAt.toUtc().toIso8601String(),
        'status': status.name,
        'replyToId': replyToId,
        'detail': detail,
      };

  Handoff copyWith({
    String? id,
    String? itemId,
    String? fromBotId,
    String? toBotId,
    String? text,
    DateTime? createdAt,
    HandoffStatus? status,
    Object? replyToId = _unset,
    Object? detail = _unset,
  }) =>
      Handoff(
        id: id ?? this.id,
        itemId: itemId ?? this.itemId,
        fromBotId: fromBotId ?? this.fromBotId,
        toBotId: toBotId ?? this.toBotId,
        text: text ?? this.text,
        createdAt: createdAt ?? this.createdAt,
        status: status ?? this.status,
        replyToId: _copied<String>(replyToId, this.replyToId),
        detail: _copied<String>(detail, this.detail),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is Handoff &&
          other.id == id &&
          other.itemId == itemId &&
          other.fromBotId == fromBotId &&
          other.toBotId == toBotId &&
          other.text == text &&
          other.createdAt == createdAt &&
          other.status == status &&
          other.replyToId == replyToId &&
          other.detail == detail;

  @override
  int get hashCode => Object.hash(
        id,
        itemId,
        fromBotId,
        toBotId,
        text,
        createdAt,
        status,
        replyToId,
        detail,
      );
}

class BotProposal {
  const BotProposal({
    required this.id,
    required this.botId,
    required this.name,
    required this.persona,
    required this.createdAt,
    this.projectPath,
    this.projectName,
    required this.status,
    this.sourceMessageId,
  });

  final String id;
  final String botId;
  final String name;
  final String persona;
  final DateTime createdAt;
  final String? projectPath;
  final String? projectName;
  final ProposalStatus status;
  final String? sourceMessageId;

  factory BotProposal.fromJson(Map<String, dynamic> json) => BotProposal(
        id: _readString(json['id']),
        botId: _readString(json['botId']),
        name: _readString(json['name']),
        persona: _readString(json['persona']),
        createdAt: _readDate(json['createdAt']),
        projectPath: json['projectPath'] as String?,
        projectName: json['projectName'] as String?,
        status: _readEnum<ProposalStatus>(
          json['status'],
          ProposalStatus.values,
          ProposalStatus.pending,
        ),
        sourceMessageId: json['sourceMessageId'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'botId': botId,
        'name': name,
        'persona': persona,
        'createdAt': createdAt.toUtc().toIso8601String(),
        'projectPath': projectPath,
        'projectName': projectName,
        'status': status.name,
        'sourceMessageId': sourceMessageId,
      };

  BotProposal copyWith({
    String? id,
    String? botId,
    String? name,
    String? persona,
    DateTime? createdAt,
    Object? projectPath = _unset,
    Object? projectName = _unset,
    ProposalStatus? status,
    Object? sourceMessageId = _unset,
  }) =>
      BotProposal(
        id: id ?? this.id,
        botId: botId ?? this.botId,
        name: name ?? this.name,
        persona: persona ?? this.persona,
        createdAt: createdAt ?? this.createdAt,
        projectPath: _copied<String>(projectPath, this.projectPath),
        projectName: _copied<String>(projectName, this.projectName),
        status: status ?? this.status,
        sourceMessageId: _copied<String>(sourceMessageId, this.sourceMessageId),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is BotProposal &&
          other.id == id &&
          other.botId == botId &&
          other.name == name &&
          other.persona == persona &&
          other.createdAt == createdAt &&
          other.projectPath == projectPath &&
          other.projectName == projectName &&
          other.status == status &&
          other.sourceMessageId == sourceMessageId;

  @override
  int get hashCode => Object.hash(
        id,
        botId,
        name,
        persona,
        createdAt,
        projectPath,
        projectName,
        status,
        sourceMessageId,
      );
}

class DeliveryChange {
  const DeliveryChange({
    required this.path,
    required this.kind,
  });

  final String path;
  final ChangeKind kind;

  factory DeliveryChange.fromJson(Map<String, dynamic> json) => DeliveryChange(
        path: _readString(json['path']),
        kind: _readEnum<ChangeKind>(
          json['kind'],
          ChangeKind.values,
          ChangeKind.added,
        ),
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'path': path,
        'kind': kind.name,
      };

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is DeliveryChange && other.path == path && other.kind == kind;

  @override
  int get hashCode => Object.hash(path, kind);
}

class Delivery {
  const Delivery({
    required this.id,
    required this.itemId,
    required this.summary,
    required this.verification,
    required this.changes,
    required this.status,
    this.detail,
  });

  final String id;
  final String itemId;
  final String summary;
  final List<String> verification;
  final List<DeliveryChange> changes;
  final DeliveryStatus status;
  final String? detail;

  factory Delivery.fromJson(Map<String, dynamic> json) => Delivery(
        id: _readString(json['id']),
        itemId: _readString(json['itemId']),
        summary: _readString(json['summary']),
        verification: _readStrings(json['verification']),
        changes: (json['changes'] as List<dynamic>? ?? const <dynamic>[])
            .map((element) => DeliveryChange.fromJson(_readMap(element)))
            .toList(growable: false),
        status: _readEnum<DeliveryStatus>(
          json['status'],
          DeliveryStatus.values,
          DeliveryStatus.uncertain,
        ),
        detail: json['detail'] as String?,
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'itemId': itemId,
        'summary': summary,
        'verification': verification.toList(),
        'changes': changes.map((change) => change.toJson()).toList(),
        'status': status.name,
        'detail': detail,
      };

  Delivery copyWith({
    String? id,
    String? itemId,
    String? summary,
    List<String>? verification,
    List<DeliveryChange>? changes,
    DeliveryStatus? status,
    Object? detail = _unset,
  }) =>
      Delivery(
        id: id ?? this.id,
        itemId: itemId ?? this.itemId,
        summary: summary ?? this.summary,
        verification: verification ?? this.verification,
        changes: changes ?? this.changes,
        status: status ?? this.status,
        detail: _copied<String>(detail, this.detail),
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is Delivery &&
          other.id == id &&
          other.itemId == itemId &&
          other.summary == summary &&
          _listEquals<String>(other.verification, verification) &&
          _listEquals<DeliveryChange>(other.changes, changes) &&
          other.status == status &&
          other.detail == detail;

  @override
  int get hashCode => Object.hash(
        id,
        itemId,
        summary,
        Object.hashAll(verification),
        Object.hashAll(changes),
        status,
        detail,
      );
}

class ProjectDecision {
  const ProjectDecision({
    required this.id,
    required this.projectId,
    required this.botId,
    required this.messageId,
    required this.text,
    required this.createdAt,
    this.replacesId,
    this.revoked = false,
  });

  final String id;
  final String projectId;
  final String botId;
  final String messageId;
  final String text;
  final DateTime createdAt;
  final String? replacesId;
  final bool revoked;

  factory ProjectDecision.fromJson(Map<String, dynamic> json) => ProjectDecision(
        id: _readString(json['id']),
        projectId: _readString(json['projectId']),
        botId: _readString(json['botId']),
        messageId: _readString(json['messageId']),
        text: _readString(json['text']),
        createdAt: _readDate(json['createdAt']),
        replacesId: json['replacesId'] as String?,
        revoked: _readBool(json['revoked']),
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'projectId': projectId,
        'botId': botId,
        'messageId': messageId,
        'text': text,
        'createdAt': createdAt.toUtc().toIso8601String(),
        'replacesId': replacesId,
        'revoked': revoked,
      };

  ProjectDecision copyWith({
    String? id,
    String? projectId,
    String? botId,
    String? messageId,
    String? text,
    DateTime? createdAt,
    Object? replacesId = _unset,
    bool? revoked,
  }) =>
      ProjectDecision(
        id: id ?? this.id,
        projectId: projectId ?? this.projectId,
        botId: botId ?? this.botId,
        messageId: messageId ?? this.messageId,
        text: text ?? this.text,
        createdAt: createdAt ?? this.createdAt,
        replacesId: _copied<String>(replacesId, this.replacesId),
        revoked: revoked ?? this.revoked,
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is ProjectDecision &&
          other.id == id &&
          other.projectId == projectId &&
          other.botId == botId &&
          other.messageId == messageId &&
          other.text == text &&
          other.createdAt == createdAt &&
          other.replacesId == replacesId &&
          other.revoked == revoked;

  @override
  int get hashCode => Object.hash(
        id,
        projectId,
        botId,
        messageId,
        text,
        createdAt,
        replacesId,
        revoked,
      );
}

class ImplementationRequest {
  const ImplementationRequest({
    required this.id,
    required this.itemId,
    required this.botId,
    required this.scope,
    required this.sourceMessageId,
    required this.status,
  });

  final String id;
  final String itemId;
  final String botId;
  final String scope;
  final String sourceMessageId;
  final ProposalStatus status;

  factory ImplementationRequest.fromJson(Map<String, dynamic> json) =>
      ImplementationRequest(
        id: _readString(json['id']),
        itemId: _readString(json['itemId']),
        botId: _readString(json['botId']),
        scope: _readString(json['scope']),
        sourceMessageId: _readString(json['sourceMessageId']),
        status: _readEnum<ProposalStatus>(
          json['status'],
          ProposalStatus.values,
          ProposalStatus.pending,
        ),
      );

  Map<String, dynamic> toJson() => <String, dynamic>{
        'id': id,
        'itemId': itemId,
        'botId': botId,
        'scope': scope,
        'sourceMessageId': sourceMessageId,
        'status': status.name,
      };

  ImplementationRequest copyWith({
    String? id,
    String? itemId,
    String? botId,
    String? scope,
    String? sourceMessageId,
    ProposalStatus? status,
  }) =>
      ImplementationRequest(
        id: id ?? this.id,
        itemId: itemId ?? this.itemId,
        botId: botId ?? this.botId,
        scope: scope ?? this.scope,
        sourceMessageId: sourceMessageId ?? this.sourceMessageId,
        status: status ?? this.status,
      );

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is ImplementationRequest &&
          other.id == id &&
          other.itemId == itemId &&
          other.botId == botId &&
          other.scope == scope &&
          other.sourceMessageId == sourceMessageId &&
          other.status == status;

  @override
  int get hashCode =>
      Object.hash(id, itemId, botId, scope, sourceMessageId, status);
}

class DeliveryDiff {
  const DeliveryDiff({
    required this.path,
    required this.kind,
    this.before,
    this.after,
    required this.isDirectory,
  });

  final String path;
  final ChangeKind kind;
  final Uint8List? before;
  final Uint8List? after;
  final bool isDirectory;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is DeliveryDiff &&
          other.path == path &&
          other.kind == kind &&
          _bytesEquals(other.before, before) &&
          _bytesEquals(other.after, after) &&
          other.isDirectory == isDirectory;

  @override
  int get hashCode => Object.hash(
        path,
        kind,
        Object.hashAll(before ?? const <int>[]),
        Object.hashAll(after ?? const <int>[]),
        isDirectory,
      );
}

class RuntimeApproval {
  const RuntimeApproval({
    required this.id,
    required this.botId,
    required this.method,
    this.title,
    this.message,
    this.options = const <String>[],
  });

  final String id;
  final String botId;
  final String method;
  final String? title;
  final String? message;
  final List<String> options;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is RuntimeApproval &&
          other.id == id &&
          other.botId == botId &&
          other.method == method &&
          other.title == title &&
          other.message == message &&
          _listEquals<String>(other.options, options);

  @override
  int get hashCode => Object.hash(
        id,
        botId,
        method,
        title,
        message,
        Object.hashAll(options),
      );
}

bool _bytesEquals(Uint8List? a, Uint8List? b) {
  if (identical(a, b)) return true;
  if (a == null || b == null || a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}
