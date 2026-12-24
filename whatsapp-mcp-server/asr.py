"""Speech-to-text in a short-lived worker process, so no model stays loaded in the MCP server.

GigaAM runs first. Whatever it does not finish goes to Whisper: an NPU server when
one is set, else faster-whisper on the CPU.
"""
import contextlib
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
from urllib.parse import urlsplit

import requests

from asr_worker import named_languages

try:
    import fcntl
except ImportError:  # Windows
    fcntl = None
    import msvcrt

HERE = os.path.dirname(os.path.abspath(__file__))
WORKER = os.path.join(HERE, "asr_worker.py")
GIGAAM_DIR = os.path.join(HERE, "gigaam")
GIGAAM_PYTHON = os.path.join(GIGAAM_DIR, ".venv", "bin", "python")
GIGAAM_MODEL_DIR = os.environ.get("WHATSAPP_GIGAAM_MODEL_DIR") or os.path.join(GIGAAM_DIR, "model")
GIGAAM_MIN_FREE_GB = float(os.environ.get("WHATSAPP_GIGAAM_MIN_FREE_GB", "4"))
BACKENDS = ("auto", "gigaam", "npu", "cpu")
BACKEND = (os.environ.get("WHATSAPP_ASR_BACKEND") or "auto").strip().lower()
# Whisper only. One language ("es") is used for every note, a list ("az,ru,en") limits the guess
# to those, and unset leaves the guess to Whisper.
WHISPER_LANGUAGE = os.environ.get("WHATSAPP_TRANSCRIBE_LANG") or None
# Whisper's own list. Importing it from faster_whisper would load the whole library into the server.
WHISPER_LANGUAGES = set("""
    af am ar as az ba be bg bn bo br bs ca cs cy da de el en es et eu fa fi fo fr gl gu ha haw he hi hr ht hu hy id is
    it ja jw ka kk km kn ko la lb ln lo lt lv mg mi mk ml mn mr ms mt my ne nl nn no oc pa pl ps pt ro ru sa sd si sk sl
    sn so sq sr su sv sw ta te tg th tk tl tr tt uk ur uz vi yi yo yue zh""".split())
# Voice notes go to this address, so only when the user names it or asks for the NPU.
NPU_ENDPOINT = os.environ.get("WHATSAPP_ASR_ENDPOINT") or None
NPU_DEFAULT_ENDPOINT = "http://127.0.0.1:52625/v1/audio/transcriptions"
# One model in memory at a time across every session on this machine.
LOCK_PATH = os.path.join(os.environ.get("XDG_RUNTIME_DIR") or tempfile.gettempdir(), "whatsapp-mcp-asr.lock")
LOADING_SECONDS = 3600  # the first use downloads the model
NOTE_SECONDS = 600  # for one note, once the model is loaded
TOO_SLOW = f"it took longer than {NOTE_SECONDS // 60} minutes"
STOPS_IN_A_ROW = 3  # after which it is the model that does not work, and not the notes
# How a worker ends when someone else stops it: Ctrl+C, a service manager, or a system out of memory.
STOPPED_FROM_OUTSIDE = (-2, -15, -9, 0xC000013A)


@contextlib.contextmanager
def one_at_a_time(path):
    """Hold a lock file that other processes respect too. Closing the file releases it."""
    with open(path, "a") as lock:
        if fcntl:
            fcntl.flock(lock, fcntl.LOCK_EX)
        else:
            while True:
                try:
                    lock.seek(0)
                    msvcrt.locking(lock.fileno(), msvcrt.LK_LOCK, 1)  # gives up after ten seconds
                    break
                except OSError:
                    continue
        yield


def _gigaam_installed():
    return os.path.isfile(GIGAAM_PYTHON) and os.path.isfile(os.path.join(GIGAAM_MODEL_DIR, "model.safetensors"))


def _ffmpeg_installed():
    return bool(shutil.which("ffmpeg") and shutil.which("ffprobe"))


def _whisper_installed():
    return importlib.util.find_spec("faster_whisper") is not None


def _mem_available_gb():
    """Free memory, or None where the system does not say (macOS, Windows)."""
    with contextlib.suppress(OSError), open("/proc/meminfo") as f:
        for line in f:
            if line.startswith("MemAvailable:"):
                return int(line.split()[1]) / 1048576
    return None


def gigaam_blocker():
    """Why GigaAM cannot run right now, or None when it can."""
    if BACKEND not in ("auto", "gigaam"):
        return f"WHATSAPP_ASR_BACKEND={BACKEND}"
    if not _gigaam_installed():
        return "not installed (run gigaam/setup.sh)"
    if not _ffmpeg_installed():
        return "it needs ffmpeg and ffprobe, which are not on the PATH"
    free = _mem_available_gb()
    if free is not None and free < GIGAAM_MIN_FREE_GB:
        return f"{free:.1f} GB of memory free, it needs {GIGAAM_MIN_FREE_GB:g} GB"
    return None


def backend_problem():
    """What is wrong with WHATSAPP_ASR_BACKEND, or None."""
    return None if BACKEND in BACKENDS else f"WHATSAPP_ASR_BACKEND is {BACKEND!r}. Use auto, gigaam, npu or cpu"


def whisper_blocker(codes):
    """Why Whisper cannot run with these languages, or None when it can."""
    unknown = [code for code in codes if code not in WHISPER_LANGUAGES]
    if unknown:
        return (f"WHATSAPP_TRANSCRIBE_LANG names {', '.join(map(repr, unknown))}, which Whisper does not know. "
                "Use codes such as en, es or az")
    return None


def _run_worker(argv, paths, language, on_text, env=None):
    """Run a worker over paths, calling on_text(path, text) per finished note and
    on_text(path, None, why) per note it could not do. When the model stops at a note, another
    worker does the ones behind it.
    Returns None, or what went wrong when the last worker did not exit cleanly."""
    left, in_vain = list(paths), 0
    while True:
        before = len(left)
        try:
            problem, stopped = _collect(argv, left, language, on_text, env)
        except OSError as e:
            return f"{type(e).__name__}: {e}"
        in_vain = in_vain + 1 if before - len(left) == 1 else 1  # one gone: it finished none before it stopped
        if not stopped or not left or in_vain == STOPS_IN_A_ROW:
            return problem


def _collect(argv, left, language, on_text, env):
    """One worker. Takes the notes off the list as they are dealt with, and returns what went wrong, and
    whether the model stopped at a note."""
    ready, too_slow = False, threading.Event()

    def give_up():
        too_slow.set()
        proc.kill()

    with tempfile.TemporaryFile() as stderr, subprocess.Popen(
        argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=stderr, encoding="utf-8", env=env
    ) as proc:
        watchdog = threading.Timer(LOADING_SECONDS, give_up)
        watchdog.start()
        try:
            # A worker that is already gone says why with its exit code. Each step fails by itself, and
            # Windows does not call it a broken pipe.
            with contextlib.suppress(OSError):
                proc.stdin.write(json.dumps({"paths": left, "language": language}))
            with contextlib.suppress(OSError):
                proc.stdin.close()
            for line in proc.stdout:
                item = json.loads(line)
                ready = ready or "ready" in item
                if ready:
                    watchdog.cancel()
                    watchdog = threading.Timer(NOTE_SECONDS, give_up)
                    watchdog.start()
                if "ready" in item:
                    continue
                left.remove(item["path"])
                if "error" in item:
                    on_text(item["path"], None, item["error"])
                else:
                    on_text(item["path"], item["text"])
            code = proc.wait()
        finally:
            watchdog.cancel()
            if proc.poll() is None:
                proc.kill()
        if code == 0:
            return None, False
        stopped = bool(ready and left and (too_slow.is_set() or code not in STOPPED_FROM_OUTSIDE))
        if stopped:
            on_text(left.pop(0), None, TOO_SLOW if too_slow.is_set() else "the model stopped at this one")
        stderr.seek(0)
        last = stderr.read().decode(errors="replace").strip().splitlines()[-1:]
        return f"exit {code}" + (f": {last[0][:200]}" if last else ""), stopped


def _gigaam(paths, language, on_text):
    env = dict(os.environ, HF_HUB_OFFLINE="1", TRANSFORMERS_OFFLINE="1")
    return _run_worker([GIGAAM_PYTHON, WORKER, "gigaam", GIGAAM_MODEL_DIR], paths, None, on_text, env=env)


def _npu(paths, language, on_text):
    address, in_vain = NPU_ENDPOINT or NPU_DEFAULT_ENDPOINT, 0
    for path in paths:
        data = {"model": "whisper-v3"}
        if language:
            data["language"] = language
        try:
            with open(path, "rb") as f, requests.Session() as session:
                # A proxy cannot reach this computer, and would get the voice note.
                session.trust_env = urlsplit(address).hostname not in ("127.0.0.1", "::1", "localhost")
                r = session.post(address, headers={"Authorization": "Bearer flm"}, files={"file": f}, data=data, timeout=NOTE_SECONDS)
            r.raise_for_status()
            text = (r.json().get("text") or "").strip()
        except requests.ConnectionError as e:
            return type(e).__name__
        except (requests.RequestException, ValueError) as e:
            on_text(path, None, TOO_SLOW if isinstance(e, requests.Timeout) else type(e).__name__)
            in_vain += 1
            if in_vain == STOPS_IN_A_ROW:
                return type(e).__name__
            continue
        in_vain = 0
        if text:
            on_text(path, text)
    return None


def _whisper(paths, language, on_text):
    return _run_worker([sys.executable, WORKER, "whisper"], paths, language, on_text)


def transcribe(paths, on_result, language=None, upgrade=(), wanted=None, on_gigaam_failure=None, not_gigaam=(),
               on_whisper_timeout=None):
    """Transcribe audio files, calling on_result(path, text, model) as each one finishes.

    `upgrade` holds notes that already have a Whisper transcript, so only GigaAM gets them.
    `wanted(path)` is asked once it is this call's turn, because another call may have done the note meanwhile.
    `on_gigaam_failure(path)` is called for each note that GigaAM tried and could not do.
    `not_gigaam` names the paths that it could not do earlier, which only Whisper gets.
    `on_whisper_timeout(path)` is called for each note that Whisper took too long over.
    Returns a list of notes on anything that did not go to plan.
    """
    codes = list(dict.fromkeys(named_languages(language or WHISPER_LANGUAGE)))
    todo, notes = list(paths), []
    if backend_problem():
        return [backend_problem()]

    def run(name, model, step, batch):
        failed = []

        def on_text(path, text, error=None):
            if error:
                failed.append(error)
                if model == "gigaam" and on_gigaam_failure:
                    on_gigaam_failure(path)
                if model != "gigaam" and error == TOO_SLOW and on_whisper_timeout:
                    on_whisper_timeout(path)
                return
            if path in todo:
                todo.remove(path)
            on_result(path, text, model)

        # The NPU server takes one language or none.
        problem = step(batch, None if step is _npu and len(codes) > 1 else ",".join(codes) or None, on_text)
        if failed:
            notes.append(f"{name} could not do {len(failed)} voice note(s): {'; '.join(list(dict.fromkeys(failed))[:5])}")
        if problem:
            notes.append(f"{name} stopped early: {problem}")

    with one_at_a_time(LOCK_PATH):
        if wanted:
            todo, upgrade = [p for p in todo if wanted(p)], [p for p in upgrade if wanted(p)]
        for_gigaam = [p for p in todo if p not in not_gigaam] + list(upgrade)
        if BACKEND in ("auto", "gigaam") and for_gigaam:
            blocker = gigaam_blocker()
            if not blocker:
                run("GigaAM", "gigaam", _gigaam, for_gigaam)
            elif BACKEND == "gigaam" or _gigaam_installed():
                notes.append(f"GigaAM not used: {blocker}")
        if BACKEND != "gigaam" and todo:
            blocker = whisper_blocker(codes)
            # The NPU server cannot restrict Whisper's language guess to a list, so auto leaves a list to the CPU.
            if not blocker and (BACKEND == "npu" or BACKEND == "auto" and NPU_ENDPOINT and len(codes) < 2):
                run("NPU Whisper", "whisper-npu", _npu, list(todo))
            if BACKEND in ("auto", "cpu") and todo:
                if not blocker and not _whisper_installed():
                    blocker = "faster-whisper is not installed. It has no build for Intel Macs and for Windows on ARM"
                if not blocker:
                    run("Whisper", "whisper", _whisper, list(todo))
            if blocker:
                notes.append(f"Whisper not used: {blocker}")
    if todo:
        notes.append(f"{len(todo)} voice note(s) could not be transcribed")
    return notes
