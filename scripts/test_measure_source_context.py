import contextlib
import importlib.util
import io
import pathlib
import sys
import tempfile
import types
import unittest
from unittest.mock import patch


script = pathlib.Path(__file__).with_name("measure-source-context.py")
spec = importlib.util.spec_from_file_location("measure_source_context", script)
measure = importlib.util.module_from_spec(spec)
spec.loader.exec_module(measure)


class MeasureSourceContextTest(unittest.TestCase):
    def test_check_compares_pair_and_full_task(self):
        tokenizer = types.SimpleNamespace(
            __version__="0.9.0",
            get_encoding=lambda _: types.SimpleNamespace(encode_ordinary=str.split),
        )
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            (root / "source.go").write_text("one two", encoding="utf-8")
            (root / "source_test.go").write_text("three", encoding="utf-8")
            helper = root / "helper.go"
            helper.write_text("four five", encoding="utf-8")
            with (
                patch.dict(sys.modules, {"tiktoken": tokenizer}),
                patch.object(measure, "BASELINE_PAIRS", {"task": ("source.go", "source_test.go", 3)}),
                patch.object(measure, "TASK_EXTRAS", {"task": (("helper.go",), 5)}),
            ):
                for flags in ([], ["--expanded"]):
                    with self.subTest(flags=flags):
                        argv = [str(script), "--root", directory, "--check", *flags]
                        with patch.object(sys, "argv", argv), contextlib.redirect_stdout(io.StringIO()):
                            self.assertEqual(measure.main(), 0)
                        helper.write_text("four five six", encoding="utf-8")
                        output = io.StringIO()
                        with patch.object(sys, "argv", argv), contextlib.redirect_stdout(output):
                            self.assertEqual(measure.main(), 1)
                        self.assertIn("= 3 (frozen 3) [OK]", output.getvalue())
                        self.assertIn("task TOTAL: 6 (frozen 5) [MISMATCH]", output.getvalue())
                        helper.write_text("four five", encoding="utf-8")

    def test_after_checks_manifest_and_reduction(self):
        tokenizer = types.SimpleNamespace(
            __version__="0.9.0",
            get_encoding=lambda _: types.SimpleNamespace(encode_ordinary=str.split),
        )
        with tempfile.TemporaryDirectory() as directory:
            source = pathlib.Path(directory) / "decision.go"
            source.write_text("two tokens", encoding="utf-8")
            argv = [str(script), "--root", directory, "--after", "--check", "--expanded"]
            with (
                patch.dict(sys.modules, {"tiktoken": tokenizer}),
                patch.object(measure, "AFTER_TASKS", {"task": (2, ("decision.go",))}),
                patch.object(measure, "BASELINE_PAIRS", {"task": ("old.go", "old_test.go", 3)}),
                patch.object(sys, "argv", argv),
                contextlib.redirect_stdout(io.StringIO()),
            ):
                self.assertEqual(measure.main(), 0)
                source.write_text("three whole tokens", encoding="utf-8")
                self.assertEqual(measure.main(), 1)
                source.write_text("one", encoding="utf-8")
                self.assertEqual(measure.main(), 1)
