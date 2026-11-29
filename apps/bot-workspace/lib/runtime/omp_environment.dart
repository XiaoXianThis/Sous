import 'dart:io';

/// Only OS paths and locale needed by a native OMP process. Provider secrets,
/// agent roots, debug flags and other application variables are not inherited.
Map<String, String> ompProcessEnvironment({String? managedHome}) {
  const systemNames = {
    'appdata', 'comspec', 'home', 'homedrive', 'homepath', 'lang', 'lc_all',
    'lc_ctype', 'localappdata', 'path', 'pathext', 'programdata', 'systemroot',
    'temp', 'tmp', 'tmpdir', 'user', 'userprofile', 'windir', 'xdg_cache_home',
    'xdg_config_home', 'xdg_data_home', 'xdg_state_home',
  };
  final environment = {
    for (final entry in Platform.environment.entries)
      if (systemNames.contains(entry.key.toLowerCase())) entry.key: entry.value,
  };
  if (managedHome == null) return environment;
  final home = Directory(managedHome);
  if (!home.isAbsolute ||
      FileSystemEntity.typeSync(home.path, followLinks: false) !=
          FileSystemEntityType.directory) {
    throw ArgumentError('Managed OMP home must be an existing absolute directory.');
  }
  final canonical = home.resolveSymbolicLinksSync();
  const redirected = {
    'home', 'userprofile', 'homedrive', 'homepath', 'appdata', 'localappdata',
  };
  environment.removeWhere((key, _) {
    final name = key.toLowerCase();
    return redirected.contains(name) || name.startsWith('xdg_');
  });
  environment['HOME'] = canonical;
  if (Platform.isWindows) {
    environment['USERPROFILE'] = canonical;
    environment['APPDATA'] = canonical;
    environment['LOCALAPPDATA'] = canonical;
  }
  return environment;
}
