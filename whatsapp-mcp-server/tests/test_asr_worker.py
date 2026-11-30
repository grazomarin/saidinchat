import unittest

from asr_worker import pick_language


class PickLanguageTest(unittest.TestCase):
    def test_ignores_languages_nobody_here_speaks(self):
        self.assertEqual(pick_language([("pt", 0.6), ("az", 0.25), ("ru", 0.1)]), "az")


if __name__ == "__main__":
    unittest.main()
