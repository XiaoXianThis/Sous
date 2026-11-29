#!/usr/bin/env python3
"""Offline checks for the Ollama provision helpers (no network, no model)."""

from __future__ import annotations

import contextlib
import io
import json
import os
import sys
import tarfile
import tempfile
import unittest
from types import SimpleNamespace
from unittest import mock
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import model_ollama as mod  # noqa: E402


class RenderTests(unittest.TestCase):
    def test_modelfile_pins_one_model_and_determinism(self) -> None:
        text = mod.render_modelfile(12288)
        self.assertIn(f"FROM {mod.BASE_MODEL}", text)
        self.assertIn("PARAMETER num_ctx 12288", text)
        self.assertIn("PARAMETER temperature 0", text)
        self.assertIn("PARAMETER seed 0", text)
        self.assertEqual(text.count("FROM "), 1)

    def test_models_yaml_is_native_openai_compat(self) -> None:
        text = mod.render_models_yaml(11434, 12288)
        self.assertIn(f"  {mod.PROVIDER_ID}:", text)
        self.assertIn("baseUrl: http://127.0.0.1:11434/v1", text)
        self.assertIn("api: openai-completions", text)
        self.assertIn("auth: none", text)
        self.assertIn(f"id: {mod.DERIVED_MODEL}", text)
        self.assertIn("contextWindow: 12288", text)


class ProbeTests(unittest.TestCase):
    def test_real_tool_call_shape_passes(self) -> None:
        reply = {
            "choices": [{
                "message": {
                    "role": "assistant",
                    "tool_calls": [{
                        "type": "function",
                        "function": {"name": mod.TOOL_NAME, "arguments": '{"value":42}'},
                    }],
                },
            }],
        }
        self.assertEqual(
            mod.classify_tool_probe(reply), (True, "tool_call_confirmed")
        )

    def test_prose_answer_does_not_pass(self) -> None:
        reply = {"choices": [{"message": {"role": "assistant", "content": "42"}}]}
        self.assertFalse(mod.classify_tool_probe(reply)[0])

    def test_wrong_tool_name_does_not_pass(self) -> None:
        reply = {
            "choices": [{
                "message": {"tool_calls": [{"function": {"name": "other"}}]},
            }],
        }
        self.assertFalse(mod.classify_tool_probe(reply)[0])


class ProcessIdentityTests(unittest.TestCase):
    record = {
        "pid": 4242,
        "binary": "/tmp/qa-home/bin/ollama",
        "start": "Mon Nov 30 10:00:00 2026",
        "port": 11434,
    }

    def test_matching_process_is_ours(self) -> None:
        original = mod.ps_fields
        mod.ps_fields = lambda pid: (self.record["start"], "/tmp/qa-home/bin/ollama serve")
        try:
            self.assertTrue(mod.is_our_server(self.record))
        finally:
            mod.ps_fields = original

    def test_stale_pid_is_never_ours(self) -> None:
        original = mod.ps_fields
        cases = [
            None,
            ("Mon Nov 30 11:00:00 2026", "/tmp/qa-home/bin/ollama serve"),
            (self.record["start"], "/usr/bin/python3 serve"),
            (self.record["start"], "/tmp/qa-home/bin/ollama"),
        ]
        try:
            for fields in cases:
                mod.ps_fields = lambda pid, fields=fields: fields
                self.assertFalse(mod.is_our_server(self.record), fields)
        finally:
            mod.ps_fields = original


class EnvironmentTests(unittest.TestCase):
    def test_omp_child_environment_never_inherits_tokens(self) -> None:
        previous = os.environ.get("GITHUB_TOKEN")
        os.environ["GITHUB_TOKEN"] = "must-not-leak"
        try:
            with tempfile.TemporaryDirectory() as directory:
                home = Path(directory)
                environment = mod.omp_environment(home)
                self.assertNotIn("GITHUB_TOKEN", environment)
                self.assertEqual(environment["HOME"], str(home))
        finally:
            if previous is None:
                os.environ.pop("GITHUB_TOKEN", None)
            else:
                os.environ["GITHUB_TOKEN"] = previous

    def test_server_environment_bounds_kv_cache(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            environment = mod.server_environment(home, 11434)
            self.assertEqual(environment["OLLAMA_NUM_PARALLEL"], "1")
            self.assertEqual(environment["OLLAMA_MAX_LOADED_MODELS"], "1")
            self.assertEqual(environment["OLLAMA_HOST"], "127.0.0.1:11434")
            self.assertEqual(environment["HOME"], str(home))


class StatusTests(unittest.TestCase):
    def test_status_artifact_has_no_secret_field(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            target = Path(directory) / "status.json"
            payload = mod.status("preflight", "blocked", "server_unhealthy", port=11434)
            output = io.StringIO()
            with contextlib.redirect_stdout(output):
                mod.emit(payload, str(target))
            written = json.loads(target.read_text(encoding="utf-8"))
            self.assertEqual(written, payload)
            self.assertNotIn("GITHUB_TOKEN", target.read_text(encoding="utf-8"))
            self.assertEqual(json.loads(output.getvalue()), payload)


class VerificationTests(unittest.TestCase):
    def test_explicit_omp_failure_is_fatal(self) -> None:
        for result in ("failed_to_run", "bad_json", "model_not_listed"):
            with self.assertRaises(mod.CliFailure) as caught:
                mod.require_omp_verification(result, True, "config")
            self.assertNotEqual(caught.exception.code, 0)
            self.assertEqual(caught.exception.payload["phase"], "config")

    def test_implicit_omp_skip_is_not_fatal(self) -> None:
        self.assertEqual(
            mod.require_omp_verification("skipped_no_omp", False, "config"),
            "skipped_no_omp",
        )


class BundleTests(unittest.TestCase):
    def test_extract_keeps_layout_libraries_and_rejects_traversal(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            archive = root / "ollama.tgz"
            bindir = root / "bin"
            bindir.mkdir()
            with tarfile.open(archive, "w:gz") as bundle:
                for name, data in (("ollama", b"binary"), ("lib/libggml.dylib", b"library")):
                    item = tarfile.TarInfo(name)
                    item.size = len(data)
                    item.mode = 0o755 if name == "ollama" else 0o644
                    bundle.addfile(item, io.BytesIO(data))
                if sys.platform != "win32":
                    link = tarfile.TarInfo("lib/libggml.1.dylib")
                    link.type = tarfile.SYMTYPE
                    link.linkname = "libggml.dylib"
                    bundle.addfile(link)
                escape = tarfile.TarInfo("../escape")
                escape.size = 2
                bundle.addfile(escape, io.BytesIO(b"xx"))
            binary = mod.extract_ollama_bundle(archive, bindir)
            self.assertEqual(Path(binary), bindir / "ollama")
            self.assertTrue((bindir / "lib" / "libggml.dylib").is_file())
            self.assertTrue(os.access(binary, os.X_OK))
            self.assertFalse((root / "escape").exists())
            if sys.platform != "win32":
                self.assertTrue((bindir / "lib" / "libggml.1.dylib").is_symlink())

    def test_process_alive_ignores_missing_pid(self) -> None:
        self.assertFalse(mod.process_alive(999999))


class TeardownTests(unittest.TestCase):
    def _record(self, home: Path) -> None:
        (home / "ollama.pid").write_text(json.dumps({
            "pid": 999999,
            "binary": "/qa/bin/ollama",
            "start": "Mon Nov 30 10:00:00 2026",
            "port": 11434,
        }), encoding="utf-8")

    def test_kill_failure_for_owned_process_is_fatal(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            self._record(home)
            with mock.patch.object(mod, "is_our_server", return_value=True), \
                    mock.patch.object(os, "kill", side_effect=PermissionError):
                with self.assertRaises(mod.CliFailure) as caught:
                    mod.command_teardown(
                        SimpleNamespace(home=home, port=11434), None,
                    )
        self.assertNotEqual(caught.exception.code, 0)
        self.assertEqual(caught.exception.payload["reason"], "kill_failed")

    def test_process_still_alive_after_sigkill_is_fatal(self) -> None:
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            self._record(home)
            with mock.patch.object(mod, "is_our_server", return_value=True), \
                    mock.patch.object(mod, "process_alive", return_value=True), \
                    mock.patch.object(mod, "TEARDOWN_WAIT_SECONDS", 0), \
                    mock.patch.object(mod.signal, "SIGKILL", 9, create=True), \
                    mock.patch.object(os, "kill", return_value=None):
                with self.assertRaises(mod.CliFailure) as caught:
                    mod.command_teardown(
                        SimpleNamespace(home=home, port=11434), None,
                    )
        self.assertNotEqual(caught.exception.code, 0)
        self.assertEqual(caught.exception.payload["reason"], "process_still_alive")


if __name__ == "__main__":
    unittest.main()
