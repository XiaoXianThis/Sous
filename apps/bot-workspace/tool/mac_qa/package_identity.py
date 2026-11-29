#!/usr/bin/env python3
"""Identify the packaged input tree and verify DMG provenance in the live job."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys


APP = "apps/bot-workspace/"


def output(*args):
    return subprocess.check_output(args)


def source_digest(checkout):
    if output("git", "-C", checkout, "rev-parse", "HEAD").decode().strip() != os.environ["GITHUB_SHA"]:
        raise SystemExit("QA checkout does not match GITHUB_SHA")
    tree = output("git", "-C", checkout, "ls-tree", "-rz", "--full-tree", "HEAD", "--", APP)
    entries = [entry + b"\0" for entry in tree.split(b"\0") if entry and
               not entry.partition(b"\t")[2].startswith((APP + "tool/mac_qa/").encode())]
    if not entries:
        raise SystemExit("Cannot identify the packaged input tree")
    return hashlib.sha256(b"".join(entries)).hexdigest()


def toolchain_digest():
    versions = {"runner_image": os.environ.get("ImageVersion", "unknown"), "versions": [
        output(*command).decode().strip() for command in (
            ("uname", "-m"), ("sw_vers",), ("xcodebuild", "-version"),
            ("flutter", "--version", "--machine"), ("rustc", "-Vv"),
            ("cargo", "-V"), ("pod", "--version"),
        )
    ]}
    # Without an identified runner image, avoid cross-run restores entirely.
    if versions["runner_image"] == "unknown":
        versions["run_id"] = os.environ["GITHUB_RUN_ID"]
    return hashlib.sha256(json.dumps(versions, sort_keys=True).encode()).hexdigest()


def dmg_hash(directory):
    with (directory / "bot-workspace-live.dmg").open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def main():
    operation, checkout, folder, *args = sys.argv[1:]
    directory = Path(folder)
    source = source_digest(checkout)
    if operation == "key":
        toolchain = toolchain_digest()
        with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf-8") as stream:
            stream.write(f"key=bot-workspace-live-v1-{source}-{toolchain}\ntoolchain={toolchain}\n")
        return
    path = directory / "package-identity.json"
    digest = dmg_hash(directory)
    if operation == "record":
        record = {"build_sha": os.environ["GITHUB_SHA"], "source_sha256": source,
                  "toolchain_sha256": args[0], "dmg_sha256": digest}
        path.write_text(json.dumps(record, sort_keys=True) + "\n", encoding="utf-8")
        return
    if operation != "verify":
        raise SystemExit(f"Unsupported package identity operation: {operation}")
    record = json.loads(path.read_text(encoding="utf-8"))
    if record["source_sha256"] != source or record["dmg_sha256"] != digest:
        raise SystemExit("The DMG is not the verified binary for this app input tree")
    if args and record["toolchain_sha256"] != args[0]:
        raise SystemExit("Cached DMG toolchain does not match the package job")
    if not args:
        record["runner_sha"] = os.environ["GITHUB_SHA"]
    print(json.dumps(record, sort_keys=True))


if __name__ == "__main__":
    main()
