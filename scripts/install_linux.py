#!/usr/bin/env python3
"""Offline installer. No invocation of downloaded code or service manager."""

import argparse
import fcntl
import gzip
import hashlib
import os
import platform
import re
import shutil
import stat
import struct
import sys
import tarfile
import tempfile
from pathlib import Path

VERSION = r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)"


ARCH = {"x86_64": "amd64", "aarch64": "arm64", "armv7l": "armv7", "armv6l": "armv6"}
ELF = {"amd64": (2, 62), "arm64": (2, 183), "armv7": (1, 40), "armv6": (1, 40)}
LIMIT = 64 * 1024 * 1024  # per compressed asset and expanded tar
REQUIRED = {"folder-radio": (0o755, 48 * 1024 * 1024), "config.example.yaml": (0o644, 1024 * 1024)}
# Archive extras are validated but never copied into the runtime payload or installed system-wide.
EXTRAS = {"README.md", "LICENSE", "CONTRIBUTING.md", "CODE_OF_CONDUCT.md", "SECURITY.md",
          "licenses/AUTHORS-DejaVu.txt", "licenses/LICENSE-DejaVu.txt", "docs/rest-api.md",
          "packaging/systemd/foldercast.service", "packaging/sysusers/foldercast.conf"}
ARCHIVE_DIRS = {"licenses", "docs", "packaging", "packaging/systemd", "packaging/sysusers"}
PAYLOAD = r"payload-[a-f0-9]{64}"
SNAPSHOT = r"selection-[a-z0-9_]+"


def require(condition, message):
    if not condition:
        raise ValueError(message)


def architecture():
    require(platform.system() == "Linux", "installation is supported only on Linux")
    arch = ARCH.get(platform.machine())
    require(arch is not None, "unsupported Linux machine architecture")
    return arch


def regular_input(path, limit):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    f = os.fdopen(fd, "rb")
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode) or not 0 < st.st_size <= limit:
        f.close()
        raise ValueError("input must be a nonempty bounded regular file")
    return f


def expected_digest(assets, filename, version):
    with regular_input(assets / "checksums.txt", 8192) as f:
        data = f.read(8193)
    require(len(data) <= 8192 and data.endswith(b"\n"), "invalid checksum manifest")
    seen = {}
    for line in data[:-1].decode("ascii").split("\n"):
        parts = line.split()
        require(len(parts) == 2, "malformed checksum manifest row")
        digest, name = parts
        require(re.fullmatch(r"[0-9a-fA-F]{64}", digest) is not None, "malformed checksum manifest row")
        require("/" not in name and "\\" not in name and name.startswith(f"folder-radio_{version}_linux_") and name not in seen,
                "manifest contains a different version or duplicate asset")
        seen[name] = digest.lower()
    require(filename in seen, "manifest does not list the exact Linux asset")
    return seen[filename]


def bounded_copy(src, dst, limit, digest=None):
    total = 0
    while True:
        chunk = src.read(128 * 1024)
        if not chunk:
            return
        total += len(chunk)
        require(total <= limit, "archive or member exceeds size limit")
        if digest is not None:
            digest.update(chunk)
        dst.write(chunk)


def validate_elf(binary, arch):
    with binary.open("rb") as f:
        header = f.read(64)
    elf_class, machine = ELF[arch]
    require(len(header) == 64 and header[:7] == b"\x7fELF" + bytes((elf_class, 1, 1))
            and struct.unpack_from("<HHI", header, 16) in ((2, machine, 1), (3, machine, 1)),
            "folder-radio is not a Linux ELF executable for the selected CPU family")


def extract(asset, expected, stage, arch):
    # Verify a private copy, then use the same bytes. Never extract paths,
    # ownership, permissions, links or extended attributes from the archive.
    with regular_input(asset, LIMIT) as src, tempfile.TemporaryFile(dir=stage) as compressed, \
            tempfile.TemporaryFile(dir=stage) as expanded:
        digest = hashlib.sha256()
        bounded_copy(src, compressed, LIMIT, digest)
        require(digest.hexdigest() == expected, "SHA-256 mismatch for selected archive")
        compressed.seek(0)
        with gzip.GzipFile(fileobj=compressed) as stream:
            bounded_copy(stream, expanded, LIMIT)
        expanded.seek(0)
        seen = set()
        with tarfile.open(fileobj=expanded, mode="r:", ignore_zeros=False) as archive:
            for member in archive:
                name = member.name
                require(name not in seen, "duplicate archive member")
                seen.add(name)
                if name in ARCHIVE_DIRS and member.type == tarfile.DIRTYPE and member.size == 0:
                    continue
                require(name in REQUIRED or name in EXTRAS, "unexpected archive member")
                require(member.type in (tarfile.REGTYPE, tarfile.AREGTYPE) and not member.issparse(),
                        "archive files must be ordinary files (no links or special files)")
                if name in REQUIRED:
                    mode, limit = REQUIRED[name]
                    require(0 < member.size <= limit, "invalid required member size")
                    with archive.extractfile(member) as src, (stage / name).open("xb") as dst:
                        bounded_copy(src, dst, limit)
                        require(dst.tell() == member.size, "truncated archive member")
                        dst.flush()
                        os.fchmod(dst.fileno(), mode)
                        os.fsync(dst.fileno())
            # tarfile can stop at an invalid header as well as a tar terminator.
            expanded.seek(archive.offset)
            tail = expanded.read()
            require(len(tail) >= 1024 and len(tail) % 512 == 0 and not any(tail), "invalid tar terminator")
        require(REQUIRED.keys() <= seen, "required release files are missing")
    validate_elf(stage / "folder-radio", arch)
    (stage / "foldercast").symlink_to("folder-radio")


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def trusted_directory(path, private=False):
    st = path.lstat()
    uid = os.geteuid()
    require(stat.S_ISDIR(st.st_mode) and st.st_uid in ((uid,) if private else (0, uid)) and
            (not (st.st_mode & 0o022) or (not private and st.st_mode & stat.S_ISVTX)),
            "prefix must use trusted, non-symlink directories (no group/other writers)")


def open_prefix(prefix):
    require(prefix.is_absolute() and ".." not in prefix.parts and prefix != Path("/"),
            "provide a dedicated absolute --prefix without '..'")
    for parent in reversed(prefix.parents):
        trusted_directory(parent)
    trusted_directory(prefix, private=True)  # pre-created by the operator
    store = prefix / ".store"
    store.mkdir(mode=0o755, exist_ok=True)
    trusted_directory(store, private=True)
    return store


def selection(prefix, store):
    pointer = prefix / "current"
    if not os.path.lexists(pointer):
        return None, None
    target = os.readlink(pointer)
    require(re.fullmatch(rf"\.store/{SNAPSHOT}", target), "not an installer-managed current pointer")
    selected = prefix / target
    trusted_directory(selected, private=True)

    def read_slot(name):
        slot = selected / name
        if name == "previous" and not os.path.lexists(slot):
            return None
        link = os.readlink(slot)
        require(re.fullmatch(rf"\.\./{PAYLOAD}", link), "invalid installer selection")
        payload = store / Path(link).name
        trusted_directory(payload, private=True)
        require((payload / "folder-radio").is_file() and (payload / "foldercast").is_symlink(),
                "installer payload is incomplete")
        return payload.name

    return read_slot("active"), read_slot("previous")


def activate(prefix, store, active, previous):
    snapshot = Path(tempfile.mkdtemp(prefix="selection-", dir=store))
    switched = False
    try:
        (snapshot / "active").symlink_to(f"../{active}")
        if previous is not None:
            (snapshot / "previous").symlink_to(f"../{previous}")
        snapshot.chmod(0o755)
        sync_directory(snapshot)
        sync_directory(store)
        with tempfile.TemporaryDirectory(prefix=".switch-", dir=prefix) as tmp:
            link = Path(tmp) / "current"
            link.symlink_to(f".store/{snapshot.name}")
            os.replace(link, prefix / "current")  # single atomic active/previous switch
            switched = True
            sync_directory(prefix)
    finally:
        if not switched:
            shutil.rmtree(snapshot)


def install(args, store, active):
    arch = architecture()
    require(re.fullmatch(VERSION, args.version), "version must be MAJOR.MINOR.PATCH without a v prefix")
    filename = f"folder-radio_{args.version}_linux_{arch}.tar.gz"
    digest = expected_digest(args.assets, filename, args.version)
    payload = f"payload-{digest}"
    with tempfile.TemporaryDirectory(prefix="stage-", dir=store) as tmp:
        stage = Path(tmp) / "payload"
        stage.mkdir(mode=0o700)
        extract(args.assets / filename, digest, stage, arch)
        target = store / payload
        if os.path.lexists(target):
            trusted_directory(target, private=True)
            # Check equivalence without executing even the previously installed binary.
            for name, (_, limit) in REQUIRED.items():
                with regular_input(target / name, limit) as old, (stage / name).open("rb") as new:
                    require(hashlib.file_digest(old, "sha256").digest() == hashlib.file_digest(new, "sha256").digest(),
                            "installed payload differs from verified archive")
            require(os.readlink(target / "foldercast") == "folder-radio" and os.access(target / "folder-radio", os.X_OK),
                    "installed payload is not executable or lacks the Foldercast alias")
        else:
            stage.chmod(0o755)
            sync_directory(stage)
            os.rename(stage, target)
            sync_directory(store)
    if active == payload:
        print("Already selected; previous selection unchanged.")
    else:
        activate(args.prefix, store, payload, active)
        print(f"Selected verified {filename}. No service was started or restarted.")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--prefix", type=Path, required=True, help="existing dedicated absolute installation directory")
    commands = parser.add_subparsers(dest="action", required=True)
    add = commands.add_parser("install", help="install, reinstall or update from local artifacts")
    add.add_argument("--assets", type=Path, required=True, help="directory containing the archive and checksums.txt")
    add.add_argument("--version", required=True)
    commands.add_parser("rollback", help="swap the current and previous verified payloads")
    args = parser.parse_args()
    os.umask(0o022)
    try:
        require(platform.system() == "Linux", "installation is supported only on Linux")
        store = open_prefix(args.prefix)
        fd = os.open(store / "lock", os.O_CREAT | os.O_RDWR | os.O_NOFOLLOW | os.O_NONBLOCK, 0o600)
        with os.fdopen(fd, "rb") as lock:
            require(stat.S_ISREG(os.fstat(fd).st_mode), "invalid installer lock")
            fcntl.flock(lock, fcntl.LOCK_EX)
            active, previous = selection(args.prefix, store)
            if args.action == "install":
                install(args, store, active)
            else:
                require(previous is not None, "no previous installation to roll back to")
                activate(args.prefix, store, previous, active)
                print("Previous payload selected. Config/state and any running service are unchanged.")
    except (OSError, ValueError, tarfile.TarError, EOFError) as err:
        parser.exit(1, f"Installation failed: {err}\n")


if __name__ == "__main__":
    main()
