# bot-workspace

- Purpose: Local desktop workspace for long-lived bots and project collaboration.
- Stack: Flutter 3.47 / Dart 3.13 or newer, SQLite, native Windows and macOS runners.
- Depends on: bundled Oh My Pi (OMP), pinned by `tool/omp.lock`; no other workspace apps.

## Tasks

Commands run in `apps/bot-workspace/`. Leave a command empty to use what `wok` detects; `wok ls bot-workspace` shows the result.

| task | command | windows |
|---|---|---|
| install | flutter pub get --enforce-lockfile | |
| dev | flutter run -d macos | flutter run -d windows |
| test | flutter test | |
| build | bash tool/package-macos.sh --out "$WOK_OUT" | powershell -NoProfile -ExecutionPolicy Bypass -File tool/package-windows.ps1 -OutFile "$WOK_OUT" |

## Conventions

- Use `build` to exercise the bundled OMP; `dev` starts the Flutter UI without an installer payload. The app never resolves OMP from `PATH`.
- Windows packaging requires Visual Studio C++ Desktop Development and Inno Setup 6. macOS packaging requires Xcode. Both need the toolchain required by Flutter’s native plugins, including Rust.
- Windows outputs a setup executable. macOS outputs a drag-to-Applications disk image; without Developer ID signing and notarization, it is for local testing only.
- The native host owns single-instance enforcement and window visibility. Closing hides the window; use the tray or macOS menu bar to reopen or explicitly quit.
- For isolated QA, set `BOT_WORKSPACE_DATA_DIR` to an absolute scratch directory before launch. Two launches for the same directory must not start two hosts.
