import 'dart:io';

import 'package:path/path.dart' as p;

/// Absolute path to the OMP executable installed with the desktop app.
String bundledOmpExecutable() {
  final executableDirectory = p.dirname(Platform.resolvedExecutable);
  if (Platform.isWindows) {
    return p.join(executableDirectory, 'runtime', 'omp.exe');
  }
  if (Platform.isMacOS) {
    return p.join(p.dirname(executableDirectory), 'Frameworks', 'OMP', 'omp');
  }
  throw UnsupportedError('No bundled OMP for ${Platform.operatingSystem}');
}
