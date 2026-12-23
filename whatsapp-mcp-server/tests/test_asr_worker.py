import unittest

from asr_worker import pick_language


class PickLanguageTest(unittest.TestCase):
    def test_keeps_to_the_languages_the_user_named(self):
        heard = [("pt", 0.6), ("az", 0.25), ("ru", 0.1)]
        self.assertEqual(pick_language(heard, "az,ru,en"), "az")
        self.assertEqual(pick_language(heard, " RU , en "), "ru")

    def test_leaves_the_choice_to_whisper_when_none_are_named(self):
        for named in (None, "", " , "):
            self.assertIsNone(pick_language([("pt", 0.6), ("az", 0.25)], named))


if __name__ == "__main__":
    unittest.main()
