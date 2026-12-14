"""从可信的 platform_self 归档恢复到空目录，不启动服务。"""

import argparse
import getpass
import gzip
import json
import os
import re
import secrets
import shutil
import sqlite3
import stat
import subprocess
import sys
import tarfile
import tempfile
import zlib
from contextlib import closing
from pathlib import Path


def read_password(path: Path | None) -> bytes:
    if path is None:
        if not sys.stdin.isatty():
            raise ValueError("非交互环境请使用 --passphrase-file")
        password = getpass.getpass("备份口令 ").encode()
    else:
        with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW), "rb") as f:
            info = os.fstat(f.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077:
                raise ValueError("口令文件须为仅所有者可读的普通文件")
            password = f.read(1025).removesuffix(b"\n").removesuffix(b"\r")
    if not password or len(password) > 1024 or any(c in password for c in b"\r\n\0"):
        raise ValueError("需要非空的单行口令")
    return password


def recover_key(share: Path, password: bytes) -> str:
    result = subprocess.run(
        [
            "openssl",
            "enc",
            "-d",
            "-aes-256-cbc",
            "-pbkdf2",
            "-md",
            "sha256",
            "-pass",
            "stdin",
            "-in",
            str(share),
        ],
        input=password + b"\n",
        capture_output=True,
        check=False,
    )
    try:
        key = json.loads(result.stdout)["masterKey"] if result.returncode == 0 else ""
        if re.fullmatch(r"[a-fA-F0-9]{64}", key):
            return key
    except (ValueError, TypeError, KeyError):
        pass
    raise ValueError("备份口令错误、密钥份额损坏或 OpenSSL 不兼容")


def unpack(archive: Path, work: Path) -> None:
    # 只接受平台打包器写入的普通文件。逐个新建，禁止路径逃逸及重复条目。
    count = 0
    with gzip.open(archive, "rb") as stream:
        with tarfile.open(fileobj=stream, mode="r|") as tar:
            for member in tar:
                parts = member.name.split("/")
                if not member.isfile() or any(p in ("", ".", "..") for p in parts):
                    raise ValueError("产物中有非法路径或非常规文件")
                if parts[0] == "data" and len(parts) >= 2:
                    count += 1
                elif member.name not in ("manifest.json", "keyshare.enc"):
                    raise ValueError("仅支持平台自备份格式")
                elif member.size > 65536:
                    raise ValueError("备份元数据超出限制")
                target = work.joinpath(*parts)
                target.parent.mkdir(parents=True, exist_ok=True)
                with tar.extractfile(member) as src, target.open("xb") as dest:
                    shutil.copyfileobj(src, dest)
                target.chmod(member.mode & 0o700 | 0o600)
        # tar 在尾部零块处停止，继续读到 gzip 尾部以检查 CRC 和截断。
        while stream.read(65536):
            pass
    manifest = json.loads((work / "manifest.json").read_bytes())
    if (
        not isinstance(manifest, dict)
        or manifest.get("type") != "platform_self"
        or manifest.get("keyShare") != "keyshare.enc"
        or manifest.get("hasDb") is not True
        or not count
        or manifest.get("entries") != count
    ):
        raise ValueError("清单与产物不匹配")


def check_database(path: Path) -> None:
    if not path.is_file() or not path.stat().st_size:
        raise ValueError("缺少数据库，请核对 --database 文件名")
    if any(Path(str(path) + ext).exists() for ext in ("-wal", "-shm", "-journal")):
        raise ValueError("旧备份含活动日志文件，需在独立副本上人工核对")
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        if db.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
            raise ValueError("数据库完整性校验失败")
        db.execute("SELECT id FROM users LIMIT 1")
        db.execute("SELECT id FROM projects LIMIT 1")


def restore(archive: Path, dest: Path, database: str, password: bytes) -> None:
    if not re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9._-]*", database):
        raise ValueError("请提供数据库文件名，不含路径")
    if dest.is_symlink() or (
        dest.exists() and (not dest.is_dir() or any(dest.iterdir()))
    ):
        raise ValueError("仅允许恢复到空目录或不存在的目录")
    dest = dest.resolve()
    env = dest.with_name(dest.name + ".env")
    if env.exists() or env.is_symlink():
        raise ValueError("同名环境文件已存在，请更换恢复目录")
    # 在同一文件系统校验完毕再发布，密钥配置存于数据目录之外。
    with tempfile.TemporaryDirectory(prefix=".custos-", dir=dest.parent) as tmp:
        work = Path(tmp)
        unpack(archive, work)
        key = recover_key(work / "keyshare.enc", password)
        check_database(work / "data" / database)
        config = work / "restore.env"
        config.write_text(
            f"CUSTOS_SECRETS_MASTER_KEY={key}\n"
            f"CUSTOS_AUTH_JWT_SECRET={secrets.token_hex(32)}\n"
            f"CUSTOS_DATABASE_DSN=/data/{database}\n",
            encoding="ascii",
        )
        config.chmod(0o600)
        os.link(config, env)
        try:
            (work / "data").rename(dest)
        except OSError:
            env.unlink()
            raise
    print(f"数据库校验通过，已恢复到 {dest}")
    print(f"环境文件 {env} 已生成。请隔离启动匹配版本并核对账号、业务数据与凭据。")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    parser.add_argument("archive", type=Path)
    parser.add_argument("--data-dir", type=Path, default=Path("./custos-data"))
    parser.add_argument("--passphrase-file", type=Path)
    parser.add_argument("--database", default="custos.db")
    args, extra = parser.parse_known_args()
    if extra:
        parser.error("参数无效。请移除命令行明文口令，使用交互输入或 --passphrase-file")
    os.umask(0o077)
    try:
        password = read_password(args.passphrase_file)
        restore(args.archive, args.data_dir, args.database, password)
    except (
        OSError,
        EOFError,
        ValueError,
        tarfile.TarError,
        sqlite3.Error,
        zlib.error,
    ) as exc:
        sys.exit(f"恢复失败。{exc}")


if __name__ == "__main__":
    main()
