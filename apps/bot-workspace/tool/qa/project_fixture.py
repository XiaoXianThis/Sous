"""Create the synthetic folders described in test/e2e/manual-gui-protocol.md.

Print the disposable root and source paths as JSON. No app data or real project
is touched. The `expected-*` folders are independent expected-byte oracles;
never authorize the app to access them.
"""

import json
from pathlib import Path
import tempfile


def main():
    root = Path(tempfile.mkdtemp(prefix="bot-workspace-qa-")).resolve()
    for parent in (root, *root.parents):
        if (parent / ".git").exists() or (parent / ".git").is_symlink():
            root.rmdir()
            raise SystemExit("use a system temporary directory with no Git ancestor")
    folders = {name: root / name for name in (
        "empty", "existing", "conflict", "app-data", "evidence", "expected-empty", "expected-existing"
    )}
    for directory in folders.values():
        directory.mkdir()
    for kind in ("existing", "conflict"):
        (folders[kind] / "README.md").write_bytes(b"initial\n")
        (folders[kind] / "obsolete.txt").write_bytes(b"old\n")
    for kind in ("expected-empty", "expected-existing"):
        (folders[kind] / "report.txt").write_bytes(b"e2e-sample\n")
    (folders["expected-existing"] / "README.md").write_bytes(b"status: done\n")
    print(json.dumps({"root": str(root), **{name: str(path) for name, path in folders.items()}}))


if __name__ == "__main__":
    main()
