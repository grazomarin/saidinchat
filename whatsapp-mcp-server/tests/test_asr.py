import ast
import os
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

import requests

import asr

NPU = asr._npu  # setUp puts a stand-in there


def fake_workers(gigaam, whisper, calls):
    """Stand-in for _run_worker: each map gives the notes that worker manages to finish, or an exception."""
    def run(argv, paths, language, on_text, env=None):
        name = "gigaam" if "gigaam" in argv else "whisper"
        calls.append((name, list(paths)))
        done = gigaam if name == "gigaam" else whisper
        for path in paths:
            if isinstance(done.get(path), Exception):
                on_text(path, None, str(done[path]))
            elif path in done:
                on_text(path, done[path])
        return None if all(p in done for p in paths) else "exit 137"
    return run


class TranscribeTest(unittest.TestCase):
    def setUp(self):
        self.results, self.calls = [], []
        self.on_result = lambda path, text, model: self.results.append((path, text, model))
        for name, value in (
            ("LOCK_PATH", os.path.join(self.enterContext(tempfile.TemporaryDirectory()), "lock")),
            ("BACKEND", "auto"),
            ("_gigaam_installed", lambda: True),
            ("_ffmpeg_installed", lambda: True),
            ("_whisper_installed", lambda: True),
            ("NPU_ENDPOINT", None),
            ("_mem_available_gb", lambda: 16.0),
            ("_npu", lambda paths, language, on_text: "server not running"),
        ):
            patcher = mock.patch.object(asr, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)

    def run_with(self, gigaam, whisper, paths, upgrade=(), **more):
        with mock.patch.object(asr, "_run_worker", fake_workers(gigaam, whisper, self.calls)):
            return asr.transcribe(paths, self.on_result, upgrade=upgrade, **more)

    def npu_calls(self, **settings):
        """The languages the NPU server was asked for, one per call, with GigaAM out of the way."""
        seen = []
        with mock.patch.multiple(asr, _mem_available_gb=lambda: 2.0, **settings,
                                 _npu=lambda paths, language, on_text: seen.append(language)):
            self.run_with({}, {"a": "W"}, ["a"])
        return seen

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

    def test_no_note_goes_to_an_npu_server_nobody_asked_for(self):
        for language in (None, "es", "az,ru,en"):
            self.assertEqual(self.npu_calls(WHISPER_LANGUAGE=language), [], language)
            self.assertEqual(self.npu_calls(WHISPER_LANGUAGE=language, BACKEND="cpu", NPU_ENDPOINT="http://127.0.0.1:9"), [], language)

    def test_npu_whisper_runs_when_it_is_chosen_or_has_an_address(self):
        self.assertEqual(self.npu_calls(BACKEND="npu"), [None])
        self.assertEqual(self.npu_calls(BACKEND="npu", WHISPER_LANGUAGE="es"), ["es"])
        self.assertEqual(self.npu_calls(BACKEND="npu", WHISPER_LANGUAGE="az,ru,en"), [None])  # it takes one or none
        self.assertEqual(self.npu_calls(NPU_ENDPOINT="http://127.0.0.1:9"), [None])
        self.assertEqual(self.npu_calls(NPU_ENDPOINT="http://127.0.0.1:9", WHISPER_LANGUAGE="es"), ["es"])

    def test_an_npu_server_on_this_computer_is_asked_without_a_proxy(self):
        seen = []

        def request(session, method, url, **options):
            seen.append(session.trust_env)
            raise requests.ConnectionError()

        with mock.patch.object(requests.Session, "request", request):
            for address in ("http://127.0.0.1:9/v1", "http://localhost:9/v1", "http://[::1]:9/v1", "https://speech.example/v1"):
                with mock.patch.object(asr, "NPU_ENDPOINT", address):
                    NPU([__file__], None, None)
        self.assertEqual(seen, [False, False, False, True])

    def test_a_note_the_npu_server_cannot_do_does_not_hold_up_the_others(self):
        def ask(*answers):
            got, folder = [], self.enterContext(tempfile.TemporaryDirectory())
            paths = [os.path.join(folder, str(n)) for n in range(len(answers))]
            for path in paths:
                open(path, "wb").close()
            replies = [answer if isinstance(answer, Exception) else mock.Mock(json=lambda: {"text": "ok"}) for answer in answers]
            with mock.patch.object(requests.Session, "post", side_effect=replies):
                error = NPU(paths, None, lambda path, text, why=None: got.append(text or why))
            return got, error

        slow, refused, gone = requests.ReadTimeout(), requests.HTTPError(), requests.ConnectionError()
        self.assertEqual(ask(slow, "", refused, ""), ([asr.TOO_SLOW, "ok", "HTTPError", "ok"], None))
        self.assertEqual(ask("", gone, ""), (["ok"], "ConnectionError"))
        self.assertEqual(ask(slow, slow, slow, ""), ([asr.TOO_SLOW] * 3, "ReadTimeout"))

    def test_an_unknown_backend_is_named(self):
        code = "import asr; print(asr.BACKEND, asr.backend_problem())"
        for setting, backend, told in ((" CPU ", "cpu", False), ("whisper", "whisper", True), ("", "auto", False)):
            run = subprocess.run([sys.executable, "-c", code], cwd=os.path.dirname(asr.__file__), capture_output=True,
                                 text=True, env=os.environ | {"WHATSAPP_ASR_BACKEND": setting})
            self.assertEqual(run.stdout.split()[0], backend, run.stderr)
            self.assertEqual("auto, gigaam, npu or cpu" in run.stdout, told, run.stdout)
        with mock.patch.object(asr, "BACKEND", "whisper"):
            notes = self.run_with({"a": "A"}, {"a": "W"}, ["a"])
        self.assertIn("WHATSAPP_ASR_BACKEND", notes[0])
        self.assertEqual(self.calls, [])

    def test_gigaam_is_not_asked_twice(self):
        self.run_with({}, {"a": "W", "b": "W"}, ["a", "b"], not_gigaam={"a"})
        self.assertEqual(self.calls, [("gigaam", ["b"]), ("whisper", ["a", "b"])])
        self.calls.clear()
        self.run_with({}, {"a": "W"}, ["a"], not_gigaam={"a"})
        self.assertEqual(self.calls, [("whisper", ["a"])])

    def test_says_when_the_npu_server_failed(self):
        with mock.patch.multiple(asr, NPU_ENDPOINT="http://127.0.0.1:9", _mem_available_gb=lambda: 2.0):
            notes = self.run_with({}, {"a": "W"}, ["a"])
        self.assertIn("server not running", notes[-1])
        self.assertEqual(self.results, [("a", "W", "whisper")])

    def test_says_nothing_about_gigaam_to_people_who_never_installed_it(self):
        with mock.patch.object(asr, "_gigaam_installed", lambda: False):
            self.assertEqual(self.run_with({}, {"a": "W"}, ["a"]), [])
            asr.BACKEND = "gigaam"
            self.assertIn("setup.sh", self.run_with({}, {}, ["a"])[0])

    def test_a_list_of_languages_is_a_choice_and_one_language_is_an_order(self):
        for setting, npu_calls in (("az,ru,en", []), ("ru", ["ru"]), ("ES", ["es"]), (" es, ", ["es"]), ("es,ES", ["es"]),
                                   (" , ", [None])):
            self.assertEqual(self.npu_calls(NPU_ENDPOINT="http://127.0.0.1:9", WHISPER_LANGUAGE=setting), npu_calls, setting)

    def test_whisper_gets_clean_codes(self):
        seen = []
        with mock.patch.multiple(asr, _mem_available_gb=lambda: 2.0, WHISPER_LANGUAGE="AZ, ru ,",
                                 _whisper=lambda paths, language, on_text: seen.append(language)):
            self.run_with({}, {}, ["a"])
        self.assertEqual(seen, ["az,ru"])

    def test_refuses_a_language_whisper_does_not_know(self):
        for setting in ("spanish", "es,xx"):
            with mock.patch.multiple(asr, _mem_available_gb=lambda: 2.0, WHISPER_LANGUAGE=setting):
                notes = self.run_with({}, {"a": "W"}, ["a"])
            self.assertEqual(self.results, [])
            self.assertTrue(any("WHATSAPP_TRANSCRIBE_LANG" in note and repr(setting.split(",")[-1]) in note for note in notes), notes)
        with mock.patch.object(asr, "WHISPER_LANGUAGE", "spanish"):  # GigaAM finds the language by itself
            self.assertEqual(self.run_with({"a": "A"}, {}, ["a"]), [])

    def test_the_language_codes_are_whispers(self):
        try:
            from faster_whisper.tokenizer import _LANGUAGE_CODES
        except ImportError:
            self.skipTest("faster-whisper has no build for this computer")
        self.assertEqual(asr.WHISPER_LANGUAGES, set(_LANGUAGE_CODES))

    def test_says_when_whisper_is_not_installed(self):
        with mock.patch.multiple(asr, _whisper_installed=lambda: False, _gigaam_installed=lambda: False):
            notes = self.run_with({}, {"a": "W"}, ["a"])
        self.assertEqual((self.results, self.calls), ([], []))
        self.assertIn("faster-whisper is not installed", notes[0])
        self.assertIn("1 voice note(s) could not be transcribed", notes[-1])

    def test_gigaam_is_not_started_without_ffmpeg(self):
        with mock.patch.object(asr, "_ffmpeg_installed", lambda: False):
            notes = self.run_with({"a": "A"}, {"a": "W"}, ["a"])
        self.assertEqual([c[0] for c in self.calls], ["whisper"])
        self.assertIn("ffmpeg", notes[0])

    def test_a_note_a_model_could_not_do_is_reported_with_the_reason(self):
        failures = []
        notes = self.run_with({"a": "A", "b": ValueError("odd audio"), "c": ValueError("odd audio")}, {"b": "W"}, ["a", "b"],
                              upgrade=["c"], on_gigaam_failure=failures.append)
        self.assertEqual(self.results, [("a", "A", "gigaam"), ("b", "W", "whisper")])
        self.assertEqual(failures, ["b", "c"])
        self.assertEqual(notes, ["GigaAM could not do 2 voice note(s): odd audio"])
        notes = self.run_with({"a": ValueError("odd audio"), "b": ValueError("too long")}, {"a": "W", "b": "W"}, ["a", "b"])
        self.assertEqual(notes, ["GigaAM could not do 2 voice note(s): odd audio; too long"])
        notes = self.run_with({"a": ValueError("odd audio")}, {"a": ValueError("no speech here")}, ["a"])
        self.assertEqual(notes, ["GigaAM could not do 1 voice note(s): odd audio", "Whisper could not do 1 voice note(s): no speech here",
                                 "1 voice note(s) could not be transcribed"])

    def test_gigaam_runs_where_free_memory_cannot_be_read(self):
        with mock.patch.object(asr, "_mem_available_gb", lambda: None):
            self.assertIsNone(asr.gigaam_blocker())


class OneAtATimeTest(unittest.TestCase):
    """Holds on Windows too, where there is no fcntl."""

    def test_a_second_caller_waits_for_the_first(self):
        path, order = os.path.join(self.enterContext(tempfile.TemporaryDirectory()), "lock"), []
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
    def test_every_alphabet_survives_where_the_system_does_not_speak_utf_8(self):
        # Both ends run in the odd locale: this process starts asr.py, which starts the real worker with a stand-in model.
        said = "Привет, sabahınız xeyir, əziz dostum"
        worker = (
            "import sys; import asr_worker\n"
            f"asr_worker.whisper = lambda language: lambda path: {said!a}\n"
            "sys.argv = ['asr_worker.py', 'whisper']; asr_worker.main()\n"
        )
        code = (
            "import asr, locale, sys; got = []\n"
            f"error = asr._run_worker([sys.executable, '-c', {worker!r}], ['a', 'b'], None, lambda p, t: got.append((p, t)))\n"
            "print(ascii((locale.getpreferredencoding(), got, error)))\n"
        )
        run = subprocess.run([sys.executable, "-c", code], cwd=os.path.dirname(asr.__file__), capture_output=True, text=True,
                             env=os.environ | {"LC_ALL": "C", "PYTHONUTF8": "0", "PYTHONCOERCECLOCALE": "0"})
        self.assertEqual(run.returncode, 0, run.stderr)
        encoding, got, error = ast.literal_eval(run.stdout)
        if encoding.lower().replace("-", "") in ("utf8", "cp65001"):
            self.skipTest("this system speaks nothing but UTF-8")
        self.assertEqual((got, error), ([("a", said), ("b", said)], None))

    def test_a_failed_note_comes_back_with_its_reason(self):
        worker = (
            "import sys; sys.path.insert(0, {!r}); import asr_worker\n"
            "def run(path):\n"
            "    if path == 'b': raise ValueError('odd\\naudio ' + 'x' * 500)\n"
            "    return path.upper()\n"
            "asr_worker.whisper = lambda language: run\n"
            "sys.argv = ['asr_worker.py', 'whisper']; asr_worker.main()\n"
        ).format(os.path.dirname(asr.__file__))
        got = []
        error = asr._run_worker([sys.executable, "-c", worker], ["a", "b", "c"], None, lambda *note: got.append(note))
        self.assertIsNone(error)
        self.assertEqual([note[:2] for note in got], [("a", "A"), ("b", None), ("c", "C")])
        self.assertTrue(got[1][2].startswith("ValueError: odd audio xxx"), got[1])
        self.assertLess(len(got[1][2]), 250)

    def test_the_note_at_which_a_loaded_model_dies_counts_as_failed(self):
        script = (
            "import json, os, sys\n"
            "paths = json.load(sys.stdin)['paths']\n"
            "{}print(json.dumps({{'ready': True}}), flush=True)\n"
            "print(json.dumps({{'path': paths[0], 'text': 'A'}}), flush=True)\n"
            "os._exit(9)\n"
        )
        for comment, failed in (("", ["b"]), ("#", [])):  # before it was loaded, no note is to blame
            got = []
            error = asr._run_worker([sys.executable, "-c", script.format(comment)], ["a", "b", "c"], None,
                                    lambda path, text, error=None: got.append((path, error)))
            self.assertIn("exit 9", error)
            self.assertEqual([path for path, why in got if why], failed)

    @unittest.skipIf(os.name == "nt", "Windows has no signals")
    def test_a_model_stopped_from_outside_blames_no_note(self):
        """Ctrl+C, the service manager, or the system running out of memory."""
        script = (
            "import json, os, signal, sys\n"
            "json.load(sys.stdin)\n"
            "signal.signal(signal.SIGINT, signal.SIG_DFL)\n"
            "print(json.dumps({{'ready': True}}), flush=True)\n"
            "os.kill(os.getpid(), {})\n"
        )
        for number, failed in ((2, []), (15, []), (9, []), (11, ["a", "b"])):  # 11: the model itself crashed
            got = []
            error = asr._run_worker([sys.executable, "-c", script.format(number)], ["a", "b"], None,
                                    lambda path, text, error=None: got.append(path))
            self.assertIn(f"exit -{number}", error)
            self.assertEqual(got, failed, number)

    # Does what the name of each note says, and writes down which notes it was started for.
    MOODY = (
        "import json, os, sys, time\n"
        "paths = json.load(sys.stdin)['paths']\n"
        "with open(sys.argv[1], 'a') as log: print(*paths, file=log)\n"
        "print(json.dumps({'ready': True}), flush=True)\n"
        "for path in paths:\n"
        "    if 'hang' in path: time.sleep(30)\n"
        "    if 'crash' in path: os._exit(9)\n"
        "    if 'slow' in path: time.sleep(.3)\n"
        "    print(json.dumps({'path': path, 'text': 'ok'}), flush=True)\n"
    )

    def run_moody(self, *paths, seconds=1.5):
        """What came back for each note, what went wrong at the end, and the notes of every start."""
        log, got = os.path.join(self.enterContext(tempfile.TemporaryDirectory()), "log"), {}
        with mock.patch.object(asr, "NOTE_SECONDS", seconds):
            error = asr._run_worker([sys.executable, "-c", self.MOODY, log], list(paths), None,
                                    lambda path, text, why=None: got.update({path: text or why}))
        with open(log) as f:
            return got, error, [line.split() for line in f]

    def test_a_note_the_model_cannot_finish_does_not_hold_up_the_ones_behind_it(self):
        for bad, why in (("hang", asr.TOO_SLOW), ("crash", "the model stopped at this one")):
            got, error, starts = self.run_moody("first", bad, "third", "fourth", seconds=.5)
            self.assertEqual(got, {"first": "ok", bad: why, "third": "ok", "fourth": "ok"})
            self.assertEqual(starts, [["first", bad, "third", "fourth"], ["third", "fourth"]])
            self.assertIsNone(error)
        got, error, starts = self.run_moody("first", "hang", seconds=.5)
        self.assertEqual((got, len(starts)), ({"first": "ok", "hang": asr.TOO_SLOW}, 1))

    def test_the_time_limit_counts_for_each_note(self):
        paths = [f"slow{n}" for n in range(8)]
        self.assertEqual(self.run_moody(*paths), (dict.fromkeys(paths, "ok"), None, [paths]))

    def test_a_model_that_never_gets_anywhere_is_not_started_for_every_note(self):
        got, error, starts = self.run_moody(*[f"crash{n}" for n in range(8)])
        self.assertEqual((len(got), len(starts)), (3, 3))
        self.assertIn("exit 9", error)
        got, error, starts = self.run_moody("crash0", "crash1", "a", "crash2", "crash3", "b")  # it does get somewhere
        self.assertEqual((got["a"], got["b"], len(starts)), ("ok", "ok", 5))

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
        with mock.patch.object(asr, "NOTE_SECONDS", 1):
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
