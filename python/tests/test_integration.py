"""Engine backed end to end tests for the Python SDK.

These mirror the Node SDK suite's full operations pass: they run the real
engine binary against a real encrypted Project instead of mocks. The binary
comes from RIZZBASE_BINARY when set, from a local Go build of the engine in
this repository (the way the Node suite builds it), or from PATH. When no
binary can be found or built, the whole class skips.
"""

import os
import pathlib
import shutil
import subprocess
import tempfile
import unittest

from rizzbase.errors import ErrorCode, RizzbaseError
from rizzbase.sdk import Rizzbase

REPO_ROOT = pathlib.Path(__file__).resolve().parents[2]
ENGINE_DIR = REPO_ROOT / "engine"


def _find_or_build_binary(directory):
    configured = os.environ.get("RIZZBASE_BINARY")
    if configured and pathlib.Path(configured).is_file():
        return str(pathlib.Path(configured).resolve())
    go = shutil.which("go")
    if go and (ENGINE_DIR / "cmd" / "rizzbase").is_dir():
        binary = pathlib.Path(directory) / ("rizzbase.exe" if os.name == "nt" else "rizzbase")
        result = subprocess.run(
            [go, "build", "-o", str(binary), "./cmd/rizzbase"],
            cwd=ENGINE_DIR,
            capture_output=True,
            text=True,
            timeout=600,
        )
        if result.returncode == 0 and binary.is_file():
            return str(binary)
    return shutil.which("rizzbase")


class EngineIntegrationTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls._temporary = tempfile.TemporaryDirectory()
        cls.addClassCleanup(cls._temporary.cleanup)
        cls.binary = _find_or_build_binary(cls._temporary.name)
        if cls.binary is None:
            raise unittest.SkipTest(
                "no engine binary available: set RIZZBASE_BINARY, install Go, or put rizzbase on PATH"
            )

    def setUp(self):
        self.directory = tempfile.TemporaryDirectory()
        self.addCleanup(self.directory.cleanup)
        self.path = str(pathlib.Path(self.directory.name) / "demo.rizz")

    def database(self, passphrase="integration passphrase"):
        return Rizzbase(self.path, passphrase, binary_path=self.binary)

    def test_create_open_write_and_read_back(self):
        database = self.database()
        self.assertEqual(database.create("Integration")["name"], "Integration")
        lobby = database.create_lobby("general")
        database.create_yap(lobby["id"], "one", {"score": 2, "user": {"active": True}})
        created = database.create_yaps(
            lobby["id"],
            [
                {"id": "two", "data": {"score": 5, "user": {"active": False}}},
                {"id": "three", "data": {"score": 8, "user": {"active": True}}},
            ],
        )
        self.assertEqual([yap["id"] for yap in created], ["two", "three"])
        self.assertEqual(database.get_yap(lobby["id"], "one"), {"score": 2, "user": {"active": True}})
        self.assertEqual(
            sorted(yap["id"] for yap in database.list_yaps(lobby["id"])),
            ["one", "three", "two"],
        )
        queried = database.query_yaps(
            lobby["id"], {"where": [{"field": "score", "operator": ">", "value": 5}]}
        )
        self.assertEqual([yap["id"] for yap in queried], ["three"])
        database.update_yap(lobby["id"], "one", {"score": 3})
        self.assertEqual(database.get_yap(lobby["id"], "one"), {"score": 3})
        self.assertEqual([entry["id"] for entry in database.list_lobbies()], [lobby["id"]])
        self.assertEqual(database.open()["name"], "Integration")
        database.delete_yap(lobby["id"], "one")
        self.assertEqual(
            sorted(yap["id"] for yap in database.list_yaps(lobby["id"])),
            ["three", "two"],
        )
        database.delete_lobby(lobby["id"])
        self.assertEqual(database.list_lobbies(), [])

    def test_wrong_passphrase_is_rejected(self):
        self.database().create("Secrets")
        with self.assertRaises(RizzbaseError) as caught:
            self.database("wrong passphrase").open()
        self.assertEqual(caught.exception.code, ErrorCode.AUTHENTICATION_FAILED)

    def test_list_lobbies_before_create_returns_empty(self):
        self.assertEqual(self.database().list_lobbies(), [])


if __name__ == "__main__":
    unittest.main()
