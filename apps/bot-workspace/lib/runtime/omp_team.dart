import 'dart:io';

/// App-owned, native two-level OMP team for one project workcopy.
///
/// Placement evidence (pinned omp/19.3.0 source plus a binary trial in an OS
/// temp directory; no user config is read or modified):
///
/// * `OmpRuntime.start` always launches with `--no-tools`, which sets
///   `restrictToolNames` and `disableExtensionDiscovery` (`main.ts` tool block).
///   `--no-tools` cannot be combined with `--extension` (`cli/args.ts:484-489`;
///   the installed binary exits 2 with that error). An external extension
///   package therefore cannot carry these roles.
/// * Native task-agent discovery walks *up* from the cwd and takes the first
///   `.omp/agents` hit (`config.ts:findAllNearestProjectConfigDirs`, used as
///   `[0]` in `task/discovery.ts`). The app-owned, per-item delivery metadata
///   parent is an ancestor of the workcopy and outside the delivery snapshot,
///   so roles placed there are discovered without writing into the workcopy.
/// * `--config` overlays outrank project/global settings and are read-only to
///   the child. The overlay only pins `task.maxRecursionDepth: 2`; no model,
///   profile, auth, tool or approval setting is added. Agent frontmatter omits
///   `model`/`thinking-level`, so the configured model is inherited.
///
/// The caller must supply a workcopy whose immediate parent is the app-owned
/// metadata root (Core guarantees this). Fail-closed rules: no nearer or
/// symlinked `.omp/agents`, no symlinked metadata `.omp`, and a pre-existing
/// metadata agents root must contain exactly the two owned role files with
/// byte-exact contents. See `work/specs/bot-workspace/tasks.md` card 0D.
const String workspaceLeadAgent = 'workspace-lead';
const String workspaceMemberAgent = 'workspace-member';

final class OmpTeam {
  OmpTeam._(
    this._staging,
    this._overlay,
    this._arguments,
    this._systemPrompt,
    this._ownedFiles,
    this._ownedDirs,
  );

  final Directory _staging;
  final File _overlay;
  final List<String> _arguments;
  final String _systemPrompt;
  final List<File> _ownedFiles;
  final List<Directory> _ownedDirs;
  bool _closed = false;

  /// OMP launch flags to append to the caller's `--no-tools` and
  /// `--tools=<tools>` arguments. Never contains auth, model or profile flags.
  List<String> get arguments => List.unmodifiable(_arguments);

  /// Native director/lead/member guidance for the root session's system prompt.
  String get systemPrompt => _systemPrompt;

  /// App-owned staging root, outside the workcopy. Holds only the depth
  /// overlay; the role files are published to the workcopy's app-owned parent.
  Directory get stagingDirectory => _staging;
  String get overlayPath => _overlay.path;
  bool get isClosed => _closed;

  /// [tools] must be the exact authorized workcopy tool list passed to
  /// `OmpRuntime.start`. It must include `task` and at least one work tool;
  /// the leaf role uses the same list without `task`.
  ///
  /// [profile] and [managedHome] remain in the signature for caller
  /// compatibility, but are deliberately unused: no personal agent config is
  /// inspected, created or changed.
  static Future<OmpTeam> prepare({
    required Directory sessionDirectory,
    required Directory workingDirectory,
    required List<String> tools,
    String? profile,
    String? managedHome,
  }) async {
    final allowed = _validatedTools(tools);
    if (!sessionDirectory.isAbsolute || !workingDirectory.isAbsolute) {
      throw ArgumentError('OMP team paths must be absolute.');
    }
    final work = Directory(_canonicalPath(workingDirectory));
    final sessions = Directory(_canonicalPath(sessionDirectory));
    if (_within(work.path, sessions.path) || _samePath(work.path, sessions.path)) {
      throw ArgumentError('sessionDirectory must be outside the workcopy.');
    }

    final parent = work.parent;
    final ompDir = Directory(_join(parent.path, '.omp'));
    final agentsDir = Directory(_join(ompDir.path, 'agents'));
    final leadSource = _leadDefinition(allowed);
    final memberSource = _memberDefinition(allowed);
    final expected = <String, String>{
      '$workspaceLeadAgent.md': leadSource,
      '$workspaceMemberAgent.md': memberSource,
    };

    // A nearer project `.omp/agents` wins outright in native discovery; it
    // would hide the app-owned root even if it declares unrelated agents.
    for (var dir = work; !_samePath(dir.path, parent.path); dir = dir.parent) {
      final omp = Directory(_join(dir.path, '.omp'));
      final nearer = Directory(_join(omp.path, 'agents'));
      _rejectLink(omp.path);
      if (nearer.existsSync() || FileSystemEntity.isLinkSync(nearer.path)) {
        throw StateError('Workcopy already has a nearer .omp/agents at ${nearer.path}; refusing to shadow it.');
      }
      if (_samePath(dir.path, dir.parent.path)) break;
    }
    _rejectLink(ompDir.path);
    _rejectLink(agentsDir.path);
    await _verifyOwnedEntries(agentsDir, expected, 'App-owned agent root');

    await sessions.create(recursive: true);
    final staging = await sessions.createTemp('omp-team-');
    final ownedFiles = <File>[];
    final ownedDirs = <Directory>[];
    try {
      final stagedAgents = Directory(_join(staging.path, 'agents'));
      await stagedAgents.create(recursive: true);
      final stagedLead = File(_join(stagedAgents.path, '$workspaceLeadAgent.md'));
      final stagedMember = File(_join(stagedAgents.path, '$workspaceMemberAgent.md'));
      final overlay = File(_join(staging.path, 'config.yml'));
      await stagedLead.writeAsString(leadSource, flush: true);
      await stagedMember.writeAsString(memberSource, flush: true);
      await overlay.writeAsString('task:\n  maxRecursionDepth: 2\n', flush: true);

      if (!ompDir.existsSync()) {
        await ompDir.create(recursive: true);
        ownedDirs.add(ompDir);
      }
      if (!agentsDir.existsSync()) {
        await agentsDir.create(recursive: false);
        ownedDirs.add(agentsDir);
      }
      // Recheck after creating directories: reuse only byte-exact files left
      // by an earlier run; never overwrite, rename or remove a non-owned file.
      await _verifyOwnedEntries(agentsDir, expected, 'App-owned agent root changed during preparation');
      await _publish(stagedLead, File(_join(agentsDir.path, '$workspaceLeadAgent.md')), ownedFiles);
      await _publish(stagedMember, File(_join(agentsDir.path, '$workspaceMemberAgent.md')), ownedFiles);

      return OmpTeam._(
        staging,
        overlay,
        <String>['--config=${overlay.path}'],
        _teamSystemPrompt,
        ownedFiles,
        ownedDirs,
      );
    } catch (_) {
      await _cleanup(staging, ownedFiles, ownedDirs);
      rethrow;
    }
  }

  /// Removes staging and the two published role files after the OMP transport
  /// has exited. Safe to call more than once.
  Future<void> close() async {
    if (_closed) return;
    _closed = true;
    await _cleanup(_staging, _ownedFiles, _ownedDirs);
  }
}

const String _teamSystemPrompt = '''
Native project team (OMP task agents, not long-lived bot contacts):

- Delegate project work that can be split through the native `task` tool with `agent: workspace-lead`. The lead may delegate leaf work only to `workspace-member` with the same tool; `workspace-member` never spawns.
- Both roles inherit the configured model and the workcopy tool allowlist. Do not request a different model, extra tools or a different approval mode for them.
- A handoff to another long-lived bot is a separate product action and never adds a level to this task tree.
''';

String _leadDefinition(List<String> tools) =>
    '---\n'
    'name: $workspaceLeadAgent\n'
    'description: App-owned project lead; delegates leaf work only to workspace-member.\n'
    'tools: [${tools.join(', ')}]\n'
    'spawns: [$workspaceMemberAgent]\n'
    '---\n'
    'You are the native project lead for this workcopy. Resolve work yourself when it cannot be split. '
    'When you delegate, use the task tool with agent $workspaceMemberAgent only; never spawn another agent. '
    'Do not widen tools, change the model or claim a result you have not received.\n';

String _memberDefinition(List<String> tools) =>
    '---\n'
    'name: $workspaceMemberAgent\n'
    'description: App-owned leaf worker; cannot spawn further agents.\n'
    'tools: [${tools.where((name) => name != 'task').join(', ')}]\n'
    'spawns: []\n'
    '---\n'
    'You are the leaf worker for this workcopy. Complete the assigned work within the authorized tools; '
    'do not spawn agents or claim authorization you were not given.\n';

List<String> _validatedTools(List<String> input) {
  if (input.isEmpty) {
    throw ArgumentError.value(input, 'tools', 'A two-level team needs the authorized workcopy tools.');
  }
  final out = <String>[];
  for (final name in input) {
    if (!_toolName(name)) {
      throw ArgumentError.value(name, 'tools', 'Invalid OMP builtin tool name.');
    }
    if (!out.contains(name)) out.add(name);
  }
  if (!out.contains('task') || out.length < 2) {
    throw ArgumentError.value(input, 'tools', 'A two-level team needs task plus at least one work tool.');
  }
  return List.unmodifiable(out);
}

bool _toolName(String value) {
  if (value.isEmpty) return false;
  bool letter(int code) => (code >= 65 && code <= 90) || (code >= 97 && code <= 122);
  if (!letter(value.codeUnitAt(0))) return false;
  for (var i = 1; i < value.length; i++) {
    final code = value.codeUnitAt(i);
    if (!letter(code) && (code < 48 || code > 57) && code != 45 && code != 95) return false;
  }
  return true;
}

Future<void> _publish(File staged, File target, List<File> ownedFiles) async {
  _rejectLink(target.path);
  final content = await staged.readAsString();
  try {
    await target.create(exclusive: true);
  } on FileSystemException {
    // An existing entry is reusable only when it is a no-follow regular file
    // with byte-exact content. Anything else propagates the original error.
    if (FileSystemEntity.typeSync(target.path, followLinks: false) != FileSystemEntityType.file ||
        await target.readAsString() != content) {
      rethrow;
    }
    return;
  }
  await target.writeAsString(content, flush: true);
  ownedFiles.add(target);
}

Future<void> _verifyOwnedEntries(
  Directory dir,
  Map<String, String> expected,
  String message,
) async {
  if (!dir.existsSync()) return;
  for (final entity in dir.listSync(followLinks: false)) {
    _rejectLink(entity.path);
    if (FileSystemEntity.typeSync(entity.path, followLinks: false) != FileSystemEntityType.file) {
      throw StateError('$message: unexpected non-file entry at ${entity.path}.');
    }
    final content = expected[_baseName(entity.path)];
    if (content == null || await (entity as File).readAsString() != content) {
      throw StateError('$message: unrecognized entry at ${entity.path}.');
    }
  }
}

Future<void> _cleanup(
  Directory staging,
  List<File> ownedFiles,
  List<Directory> ownedDirs,
) async {
  for (final file in ownedFiles.reversed) {
    try {
      if (file.existsSync()) await file.delete();
    } on FileSystemException {
      // Best effort; never mask the original error.
    }
  }
  for (final dir in ownedDirs.reversed) {
    try {
      await dir.delete();
    } on FileSystemException {
      // Non-empty or already gone: leave other owners' entries alone.
    }
  }
  try {
    if (staging.existsSync()) await staging.delete(recursive: true);
  } on FileSystemException {
    // Best effort.
  }
}

void _rejectLink(String path) {
  if (FileSystemEntity.isLinkSync(path)) {
    throw StateError('Refusing symlinked OMP agent root at $path.');
  }
}

/// Canonical path through symlinks for existing ancestors; missing suffixes
/// are appended so containment checks never rely on an uncanonicalized cwd.
String _canonicalPath(Directory dir) {
  if (dir.existsSync()) return dir.resolveSymbolicLinksSync();
  final name = _baseName(dir.path);
  if (name.isEmpty || _samePath(dir.path, dir.parent.path)) return dir.path;
  return _join(_canonicalPath(dir.parent), name);
}

String _baseName(String path) {
  final slash = path.lastIndexOf('/');
  final backslash = path.lastIndexOf('\\');
  return path.substring((slash > backslash ? slash : backslash) + 1);
}

String _join(String left, String right) =>
    left.endsWith('/') || left.endsWith('\\') ? '$left$right' : '$left${Platform.pathSeparator}$right';

String _comparablePath(String value) => Platform.isWindows
    ? value.replaceAll('\\', '/').toLowerCase()
    : value;

bool _samePath(String left, String right) => _comparablePath(left) == _comparablePath(right);

bool _within(String directory, String file) {
  final base = _comparablePath(directory);
  return _comparablePath(file).startsWith(base.endsWith('/') ? base : '$base/');
}
