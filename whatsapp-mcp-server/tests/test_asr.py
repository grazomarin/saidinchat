import json
import os
import sys
import tempfile
import threading
import time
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


    def test_says_nothing_about_gigaam_to_people_who_never_installed_it(self):
        with mock.patch.object(asr, "_gigaam_installed", lambda: False):
            self.assertEqual(self.run_with({}, {"a": "W"}, ["a"]), [])
            asr.BACKEND = "gigaam"
            self.assertIn("setup.sh", self.run_with({}, {}, ["a"])[0])

    def test_a_list_of_languages_is_a_choice_and_one_language_is_an_order(self):
        for setting, npu_calls in (("az,ru,en", []), ("ru", ["ru"])):
            seen = []
            with mock.patch.object(asr, "WHISPER_LANGUAGE", setting), \
                    mock.patch.object(asr, "_mem_available_gb", lambda: 2.0), \
                    mock.patch.object(asr, "_npu", lambda paths, language, on_text: seen.append(language)):
                self.run_with({}, {"a": "W"}, ["a"])
            self.assertEqual(seen, npu_calls, setting)

    def test_gigaam_runs_where_free_memory_cannot_be_read(self):
        with mock.patch.object(asr, "_mem_available_gb", lambda: None):
            self.assertIsNone(asr.gigaam_blocker())


class OneAtATimeTest(unittest.TestCase):
    """Holds on Windows too, where there is no fcntl."""

    def test_a_second_caller_waits_for_the_first(self):
        path, order = os.path.join(tempfile.mkdtemp(), "lock"), []
        entered = threading.Event()

        def second():
            entered.set()
            with asr.one_at_a_time(path):
                order.append("second")

        with asr.one_at_a_time(path):
            other = threading.Thread(target=second)
            other.start()
            entered.wait(5)
            time.sleep(0.3)
            order.append("first")
        other.join(15)
        self.assertEqual(order, ["first", "second"])


class RunWorkerTest(unittest.TestCase):
    def test_a_slow_first_download_does_not_count_as_a_hang(self):
        script = (
            "import json, sys, time\n"
            "paths = json.load(sys.stdin)['paths']\n"
            "time.sleep(1.2)\n"
            "print(json.dumps({'ready': True}), flush=True)\n"
            "print(json.dumps({'path': paths[0], 'text': 'A'}), flush=True)\n"
            "time.sleep(30)\n"
        )
        got, started = [], time.monotonic()
        with mock.patch.object(asr, "worker_seconds", lambda notes: 1):
            error = asr._run_worker([sys.executable, "-c", script], ["a"], None, lambda p, t: got.append(t))
        self.assertEqual(got, ["A"])
        self.assertTrue(error)
        self.assertLess(time.monotonic() - started, 15)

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
