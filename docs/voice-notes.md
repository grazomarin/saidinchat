# Voice notes

Voice notes are transcribed on your computer. None goes to an online service, unless you enter the address of one yourself. Each transcript is saved next to its message, so a note is transcribed once and can then be found by searching.

A short-lived helper process does the work and then leaves memory again. Only one runs at a time on a computer, so a second request waits for the first.

## Whisper

[Whisper](https://github.com/SYSTRAN/faster-whisper) (`large-v3-turbo`) is used unless you install something else. It knows about 100 languages, runs without a graphics card and downloads 1.6 GB on first use. On the author's laptop, three notes of about 30 seconds in total took 33 seconds, most of it for loading the model.

- `WHATSAPP_TRANSCRIBE_LANG`: by default Whisper guesses the language of each note. For clips of a few seconds the guess can be wrong. If your chats are in two or three languages, name them: `es,en`. A single language (`es`) is used for every note.
- `WHATSAPP_WHISPER_MODEL`: a smaller model, such as `small`, is faster and makes more mistakes.

## GigaAM, for people who mix languages

[GigaAM Multilingual](https://huggingface.co/ai-sage/GigaAM-Multilingual-v2) copes well with several languages inside one note. The author chose it over Whisper for notes that mix Azerbaijani, Russian and English, in a blind comparison on his own notes.

Install it only if everyone in your chats speaks one of its languages: Armenian, Azerbaijani, Bashkir, Belarusian, Dutch, English, French, Georgian, German, Italian, Kazakh, Kyrgyz, Polish, Portuguese, Romanian, Russian, Spanish, Tajik, Tatar, Turkmen and Uzbek. Once it is installed, it goes first and also replaces transcripts that Whisper made.

```bash
whatsapp-mcp-server/gigaam/setup.sh
```

It needs Linux or a Mac with Apple silicon, `ffmpeg` and `ffprobe` (both come with FFmpeg), and about 5 GB of free memory while it runs. When less than `WHATSAPP_GIGAAM_MIN_FREE_GB` (4) is free on Linux, Whisper takes over.

`WHATSAPP_ASR_BACKEND` chooses for you: `auto` (the default), `gigaam` or `cpu` (Whisper only). `npu` sends the notes to a Whisper server that you run yourself, at the address in `WHATSAPP_ASR_ENDPOINT` (by default `http://127.0.0.1:52625/v1/audio/transcriptions`). With `auto`, that server is used as soon as you set the address.
