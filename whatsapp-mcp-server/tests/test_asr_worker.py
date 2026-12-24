import sys
import types
import unittest
from unittest import mock

import asr_worker
from asr_worker import pick_language


class PickLanguageTest(unittest.TestCase):
    def test_keeps_to_the_languages_the_user_named(self):
        heard = [("pt", 0.6), ("az", 0.25), ("ru", 0.1)]
        self.assertEqual(pick_language(heard, "az,ru,en"), "az")
        self.assertEqual(pick_language(heard, " RU , en "), "ru")

    def test_leaves_the_choice_to_whisper_when_none_are_named(self):
        for named in (None, "", " , "):
            self.assertIsNone(pick_language([("pt", 0.6), ("az", 0.25)], named))


class LoadWhisperTest(unittest.TestCase):
    """A stand-in for faster-whisper, so nothing is loaded or downloaded."""

    def loads(self, *problems):
        """How often Whisper was loaded, and whether each time could reach Hugging Face."""
        tries, problems = [], list(problems)

        def model(name, local_files_only=False, **options):
            tries.append((name, "from disk" if local_files_only else "with the network"))
            if problems:
                raise problems.pop(0)

        with mock.patch.dict(sys.modules, faster_whisper=types.SimpleNamespace(WhisperModel=model)), \
                mock.patch.object(asr_worker, "WHISPER_MODEL", "some-model"):
            asr_worker.whisper(None)
        return tries

    def test_a_model_on_disk_is_loaded_without_the_network(self):
        self.assertEqual(self.loads(), [("some-model", "from disk")])

    def test_a_missing_or_half_downloaded_model_is_downloaded(self):
        for problem in (FileNotFoundError("no snapshot"), RuntimeError("Unable to open file 'model.bin'")):
            self.assertEqual(self.loads(problem), [("some-model", "from disk"), ("some-model", "with the network")])

    def test_a_model_that_cannot_be_had_says_why(self):
        with self.assertRaisesRegex(OSError, "no network"):
            self.loads(FileNotFoundError("no snapshot"), OSError("no network"))


if __name__ == "__main__":
    unittest.main()
