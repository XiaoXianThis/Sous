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
- `build` produces a test installer by default: unsigned Windows setup or an ad-hoc-signed macOS app in a DMG. Neither is a production distribution.
- Windows production packaging: `powershell -NoProfile -File tool/package-windows.ps1 -Distribution -CertificateThumbprint <thumbprint> -TimestampUrl <https-rfc3161-url> -OutFile <setup.exe>`. Provide a trusted code-signing certificate in the build user's `CurrentUser\My` certificate store, its usable signing key, Windows SDK SignTool and a trusted RFC 3161 timestamp service. The signing key stays with its Windows provider.
- For commercial use, review the license terms for the installed Inno Setup version and the publisher's [commercial-license guidance](https://jrsoftware.org/inno-setup/purchase). The publisher requests a purchase from commercial users and states that purchase is not strictly required; local test packaging does not require a signing identity.
- macOS production packaging: `bash tool/package-macos.sh --distribution --sign-identity '<Developer ID Application name>' --notary-profile '<Keychain profile>' --out <image.dmg>`. Provide a Developer ID Application signing identity in Keychain and a provisioned `xcrun notarytool` Keychain profile. The script checks Developer ID signing and requires accepted notarization and a valid stapled ticket before exposing the DMG. Do not pass passwords or tokens as script arguments.
- The native host owns single-instance enforcement and window visibility. Closing hides the window; use the tray or macOS menu bar to reopen or explicitly quit.
- For isolated QA, set `BOT_WORKSPACE_DATA_DIR` to an absolute scratch directory before launch. Two launches for the same directory must not start two hosts.
