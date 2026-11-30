import json
import os
import sys
import tempfile
import unittest
from unittest import mock

import asr


def fake_workers(gigaam, whisper, calls):
    """Stand-in for _run_worker: each map gives the notes that worker manages to finish."""
    def run(argv, paths, language, on_text, env=None):
        name = "gigaam" if "gigaam" in argv else "whisper"
        calls.append((name, list(paths)))
        done = gigaam if name == "gigaam" else whisper
        for path in paths:
            if path in done:
                on_text(path, done[path])
        return None if all(p in done for p in paths) else "exit 137"
    return run


class TranscribeTest(unittest.TestCase):
    def setUp(self):
        self.results, self.calls = [], []
        self.on_result = lambda path, text, model: self.results.append((path, text, model))
        for name, value in (
            ("LOCK_PATH", os.path.join(tempfile.mkdtemp(), "lock")),
            ("BACKEND", "auto"),
            ("_gigaam_installed", lambda: True),
            ("_mem_available_gb", lambda: 16.0),
            ("_npu", lambda paths, language, on_text: "server not running"),
        ):
            patcher = mock.patch.object(asr, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def run_with(self, gigaam, whisper, paths, upgrade=()):
        with mock.patch.object(asr, "_run_worker", fake_workers(gigaam, whisper, self.calls)):
            return asr.transcribe(paths, self.on_result, upgrade=upgrade)

    def test_gigaam_handles_everything(self):
        notes = self.run_with({"a": "A", "b": "B"}, {}, ["a", "b"])
        self.assertEqual(self.results, [("a", "A", "gigaam"), ("b", "B", "gigaam")])
        self.assertEqual(notes, [])
        self.assertEqual([c[0] for c in self.calls], ["gigaam"])

    def test_low_memory_goes_straight_to_whisper(self):
        with mock.patch.object(asr, "_mem_available_gb", lambda: 2.0):
            notes = self.run_with({"a": "A"}, {"a": "W"}, ["a"])
        self.assertEqual(self.results, [("a", "W", "whisper")])
        self.assertEqual([c[0] for c in self.calls], ["whisper"])
        self.assertIn("2.0 GB", notes[0])

    def test_whisper_finishes_only_what_has_no_transcript(self):
        notes = self.run_with({"a": "A"}, {"b": "W", "c": "W"}, ["a", "b"], upgrade=["c"])
        self.assertEqual(self.results, [("a", "A", "gigaam"), ("b", "W", "whisper")])
        self.assertEqual(self.calls, [("gigaam", ["a", "b", "c"]), ("whisper", ["b"])])
        self.assertIn("exit 137", notes[0])

    def test_reports_notes_nothing_could_transcribe(self):
        notes = self.run_with({}, {}, ["a"])
        self.assertEqual(self.results, [])
        self.assertIn("1 voice note", notes[-1])


    def test_npu_whisper_is_skipped_unless_a_language_is_given(self):
        seen = []
        with mock.patch.object(asr, "_mem_available_gb", lambda: 2.0), \
                mock.patch.object(asr, "_npu", lambda paths, language, on_text: seen.append(language)):
            self.run_with({}, {"a": "W"}, ["a"])
            asr.BACKEND = "npu"
            self.run_with({}, {}, ["a"])
        self.assertEqual(seen, [None])


class RunWorkerTest(unittest.TestCase):
    def test_a_worker_that_cannot_start_is_an_error_not_a_crash(self):
        error = asr._run_worker(["/nonexistent/python"], ["a"], None, lambda p, t: None)
        self.assertIn("FileNotFoundError", error)
        died = asr._run_worker([sys.executable, "-c", "import sys; sys.stdin.close(); sys.exit(2)"],
                               ["a"] * 50000, None, lambda p, t: None)
        self.assertIn("exit 2", died)

    def test_streams_results_and_reports_a_crash(self):
        script = (
            "import json, sys\n"
            "for p in json.load(sys.stdin)['paths'][:2]:\n"
            "    print(json.dumps({'path': p, 'text': p.upper()}), flush=True)\n"
            "print('boom', file=sys.stderr)\n"
            "sys.exit(3)\n"
        )
        got = []
        error = asr._run_worker([sys.executable, "-c", script], ["a", "b", "c"], None, lambda p, t: got.append((p, t)))
        self.assertEqual(got, [("a", "A"), ("b", "B")])
        self.assertIn("exit 3", error)
        self.assertIn("boom", error)


if __name__ == "__main__":
    unittest.main()
