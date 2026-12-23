"""Speech-to-text in a short-lived worker process, so no model stays loaded in the MCP server.

GigaAM runs first. Whatever it does not finish goes to Whisper: the NPU server
when it answers, else faster-whisper on the CPU.
"""
import contextlib
import json
import os
import subprocess
import sys
import tempfile
import threading

import requests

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
BACKEND = os.environ.get("WHATSAPP_ASR_BACKEND", "auto")  # auto | gigaam | npu | cpu
# Whisper only. One language ("es") is used for every note, a list ("az,ru,en") limits the guess
# to those, and unset leaves the guess to Whisper.
WHISPER_LANGUAGE = os.environ.get("WHATSAPP_TRANSCRIBE_LANG") or None
NPU_ENDPOINT = os.environ.get("WHATSAPP_ASR_ENDPOINT", "http://127.0.0.1:52625/v1/audio/transcriptions")
# One model in memory at a time across every session on this machine.
LOCK_PATH = os.path.join(os.environ.get("XDG_RUNTIME_DIR") or tempfile.gettempdir(), "whatsapp-mcp-asr.lock")
LOADING_SECONDS = 3600  # the first use downloads the model


def worker_seconds(notes):
    """How long a worker may take over this many notes once its model is loaded."""
    return 300 + 120 * notes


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
    free = _mem_available_gb()
    if free is not None and free < GIGAAM_MIN_FREE_GB:
        return f"{free:.1f} GB of memory free, it needs {GIGAAM_MIN_FREE_GB:g} GB"
    return None


def _run_worker(argv, paths, language, on_text, env=None):
    """Run one worker over paths, calling on_text(path, text) per finished note.
    Returns None, or what went wrong when the worker did not exit cleanly."""
    try:
        return _collect(argv, paths, language, on_text, env)
    except OSError as e:
        return f"{type(e).__name__}: {e}"


def _collect(argv, paths, language, on_text, env):
    with tempfile.TemporaryFile() as stderr, subprocess.Popen(
        argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=stderr, text=True, env=env
    ) as proc:
        watchdog = threading.Timer(LOADING_SECONDS, proc.kill)
        watchdog.start()
        try:
            try:
                proc.stdin.write(json.dumps({"paths": paths, "language": language}))
                proc.stdin.close()
            except BrokenPipeError:
                pass
            for line in proc.stdout:
                item = json.loads(line)
                if "ready" in item:
                    watchdog.cancel()
                    watchdog = threading.Timer(worker_seconds(len(paths)), proc.kill)
                    watchdog.start()
                else:
                    on_text(item["path"], item["text"])
            code = proc.wait()
        finally:
            watchdog.cancel()
            if proc.poll() is None:
                proc.kill()
        if code == 0:
            return None
        stderr.seek(0)
        last = stderr.read().decode(errors="replace").strip().splitlines()[-1:]
        return f"exit {code}" + (f": {last[0][:200]}" if last else "")


def _gigaam(paths, language, on_text):
    env = dict(os.environ, HF_HUB_OFFLINE="1", TRANSFORMERS_OFFLINE="1")
    return _run_worker([GIGAAM_PYTHON, WORKER, "gigaam", GIGAAM_MODEL_DIR], paths, None, on_text, env=env)


def _npu(paths, language, on_text):
    for path in paths:
        data = {"model": "whisper-v3"}
        if language:
            data["language"] = language
        try:
            with open(path, "rb") as f:
                r = requests.post(NPU_ENDPOINT, headers={"Authorization": "Bearer flm"},
                                  files={"file": f}, data=data, timeout=300)
            r.raise_for_status()
            text = (r.json().get("text") or "").strip()
        except (requests.RequestException, ValueError) as e:
            return type(e).__name__
        if text:
            on_text(path, text)
    return None


def _whisper(paths, language, on_text):
    return _run_worker([sys.executable, WORKER, "whisper"], paths, language, on_text)


def transcribe(paths, on_result, language=None, upgrade=(), wanted=None):
    """Transcribe audio files, calling on_result(path, text, model) as each one finishes.

    `upgrade` holds notes that already have a Whisper transcript, so only GigaAM gets them.
    `wanted(path)` is asked once it is this call's turn, because another call may have done the note meanwhile.
    Returns a list of notes on anything that did not go to plan.
    """
    language = language or WHISPER_LANGUAGE
    one_language = language if language and "," not in language else None
    todo, notes = list(paths), []

    def run(model, step, batch):
        def on_text(path, text):
            if path in todo:
                todo.remove(path)
            on_result(path, text, model)
        return step(batch, one_language if step is _npu else language, on_text)

    with one_at_a_time(LOCK_PATH):
        if wanted:
            todo, upgrade = [p for p in todo if wanted(p)], [p for p in upgrade if wanted(p)]
        if BACKEND in ("auto", "gigaam") and (todo or upgrade):
            blocker = gigaam_blocker()
            error = None if blocker else run("gigaam", _gigaam, todo + list(upgrade))
            if blocker and (BACKEND == "gigaam" or _gigaam_installed()):
                notes.append(f"GigaAM not used: {blocker}")
            elif error:
                notes.append(f"GigaAM stopped early: {error}")
        # The NPU server cannot restrict Whisper's language guess, so auto uses it only with one set language.
        if (BACKEND == "npu" or (BACKEND == "auto" and one_language)) and todo:
            error = run("whisper-npu", _npu, list(todo))
            if error and BACKEND == "npu":
                notes.append(f"NPU Whisper stopped early: {error}")
        if BACKEND in ("auto", "cpu") and todo:
            error = run("whisper", _whisper, list(todo))
            if error:
                notes.append(f"Whisper stopped early: {error}")
    if todo:
        notes.append(f"{len(todo)} voice note(s) could not be transcribed")
    return notes
