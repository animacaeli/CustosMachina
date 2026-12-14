"""对外部恢复命令做黑盒测试，使用临时 SQLite 和真实的 OpenSSL。"""

import io
import json
import secrets
import sqlite3
import subprocess
import tarfile
import tempfile
import unittest
from contextlib import closing
from pathlib import Path


class RestoreTest(unittest.TestCase):
    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.archive = self.root / "snapshot.tar.gz"
        self.target = self.root / "restored"
        self.env = self.root / "restored.env"
        self.password = self.root / "password"
        self.password.write_text(secrets.token_hex(16))
        self.password.chmod(0o600)
        self.master = secrets.token_hex(32)
        db_path = self.root / "fixture.db"
        with closing(sqlite3.connect(db_path)) as db:
            db.executescript(
                "CREATE TABLE users(id INTEGER); INSERT INTO users VALUES(7);"
                "CREATE TABLE projects(id INTEGER); INSERT INTO projects VALUES(9);"
            )
        share = subprocess.run(
            [
                "openssl",
                "enc",
                "-aes-256-cbc",
                "-pbkdf2",
                "-pass",
                f"file:{self.password}",
            ],
            input=json.dumps({"masterKey": self.master}).encode(),
            capture_output=True,
            check=True,
        )
        self.files = {
            "keyshare.enc": share.stdout,
            "data/custom.db": db_path.read_bytes(),
            "manifest.json": json.dumps(
                {
                    "type": "platform_self",
                    "keyShare": "keyshare.enc",
                    "hasDb": True,
                    "entries": 1,
                }
            ).encode(),
        }

    def pack(self) -> None:
        with tarfile.open(self.archive, "w:gz") as archive:
            for name, data in self.files.items():
                entry = tarfile.TarInfo(name)
                entry.size = len(data)
                archive.addfile(entry, io.BytesIO(data))

    def run_restore(self, *, success: bool = False) -> None:
        result = subprocess.run(
            [
                str(Path(__file__).with_name("restore.sh").resolve()),
                str(self.archive),
                "--database",
                "custom.db",
                "--data-dir",
                str(self.target),
                "--passphrase-file",
                str(self.password),
            ],
            capture_output=True,
            text=True,
            check=False,
        )
        output = result.stdout + result.stderr
        self.assertNotIn(self.password.read_text(), output)
        self.assertNotIn(self.master, output)
        self.assertEqual(result.returncode == 0, success, output)
        if not success:
            self.assertFalse(self.env.exists())
            self.assertFalse((self.target / "custom.db").exists())

    def test_empty_destination_and_private_env(self) -> None:
        self.pack()
        self.target.mkdir()
        self.run_restore(success=True)
        self.assertEqual(self.env.stat().st_mode & 0o777, 0o600)
        config = dict(row.split("=", 1) for row in self.env.read_text().splitlines())
        self.assertEqual(config["CUSTOS_SECRETS_MASTER_KEY"], self.master)
        self.assertEqual(len(config["CUSTOS_AUTH_JWT_SECRET"]), 64)
        self.assertEqual(config["CUSTOS_DATABASE_DSN"], "/data/custom.db")
        with closing(sqlite3.connect(self.target / "custom.db")) as db:
            self.assertEqual(db.execute("SELECT id FROM projects").fetchone(), (9,))

    def test_wrong_password_and_insecure_permissions(self) -> None:
        self.pack()
        self.password.chmod(0o644)
        self.run_restore()
        self.password.chmod(0o600)
        self.password.write_text(secrets.token_hex(24))
        self.run_restore()

    def test_refuse_to_merge(self) -> None:
        self.pack()
        self.target.mkdir()
        existing = self.target / "keep"
        existing.write_text("unchanged")
        self.run_restore()
        self.assertEqual(existing.read_text(), "unchanged")

    def test_invalid_archives_do_not_write_destination(self) -> None:
        self.pack()
        self.archive.write_bytes(self.archive.read_bytes()[:-6])
        self.run_restore()
        for name, data in [
            ("data/custom.db", b"broken"),
            ("data/../../outside", b"never"),
            ("manifest.json", b"{}"),
        ]:
            with self.subTest(name=name):
                before = self.files.copy()
                self.files[name] = data
                self.pack()
                self.run_restore()
                self.assertFalse((self.root / "outside").exists())
                self.files = before
