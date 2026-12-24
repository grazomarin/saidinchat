"""Worker started by asr.py: transcribe a batch of files, one JSON line per note, with its text or its error.

Runs under the MCP server's interpreter for Whisper and under gigaam/.venv for GigaAM.

    asr_worker.py whisper            < {"paths": [...], "language": "az" | "az,ru,en" | null}
    asr_worker.py gigaam <model_dir> < {"paths": [...]}

The first line of output says that the model is loaded.
"""
import json
import os
import subprocess
import sys

WHISPER_MODEL = os.environ.get("WHATSAPP_WHISPER_MODEL", "large-v3-turbo")


def named_languages(setting):
    return [code.strip().lower() for code in (setting or "").split(",") if code.strip()]


def pick_language(probs, setting):
    """The likeliest of the named languages, or None when none are named.

    Whisper's unrestricted guess lands on unrelated languages for clips of a few seconds, so naming
    the two or three languages you speak helps."""
    probs = dict(probs or [])
    return max(named_languages(setting), key=lambda code: probs.get(code, 0.0), default=None)


def whisper(language):
    from faster_whisper import WhisperModel

    options = {"device": "cpu", "compute_type": "int8"}
    try:
        # Without this it asks Hugging Face for a newer version every time.
        model = WhisperModel(WHISPER_MODEL, local_files_only=True, **options)
    except Exception:  # not there, or only a part of it, which gives another error
        model = WhisperModel(WHISPER_MODEL, **options)

    def run(path):
        lang = language
        if len(named_languages(language)) > 1:
            _, info = model.transcribe(path, beam_size=1, vad_filter=True)
            lang = pick_language(info.all_language_probs, language)
        segments, _ = model.transcribe(path, beam_size=5, vad_filter=True, language=lang)
        return " ".join(s.text.strip() for s in segments).strip()

    return run


def _duration(path):
    out = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path],
        capture_output=True, text=True, check=True,
    ).stdout
    return float(out.strip())


def _text(value):
    if isinstance(value, (list, tuple)):
        return " ".join(_text(v) for v in value).strip()
    return getattr(value, "text", value if isinstance(value, str) else str(value)).strip()


def gigaam(model_dir):
    import torch
    from transformers import AutoModel

    model = AutoModel.from_pretrained(
        model_dir, trust_remote_code=True, language="auto", device="cpu", local_files_only=True
    ).eval()

    def run(path):
        with torch.inference_mode():
            # model.transcribe rejects audio of 30 s or more.
            call = model.transcribe if _duration(path) < 29.5 else model.transcribe_longform
            return _text(call(path, language="auto")["e2e"])

    return run


def main():
    # Not the encoding of the system, which on Windows cannot write most alphabets.
    out = os.fdopen(os.dup(1), "w", encoding="utf-8")
    os.dup2(2, 1)  # asr.py parses stdout, so library prints go to stderr
    request = json.load(sys.stdin.buffer)
    if hasattr(os, "nice"):  # not on Windows
        os.nice(10)
    run = gigaam(sys.argv[2]) if sys.argv[1] == "gigaam" else whisper(request.get("language"))
    print(json.dumps({"ready": True}), file=out, flush=True)
    for path in request["paths"]:
        try:
            done = {"text": run(path)}
        except Exception as e:
            print(f"{path}: {e!r}", file=sys.stderr)
            done = {"error": " ".join(f"{type(e).__name__}: {e}".split())[:200]}
        print(json.dumps({"path": path, **done}, ensure_ascii=False), file=out, flush=True)


if __name__ == "__main__":
    main()
