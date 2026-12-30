"""Regression smoke checks for scripts/install_linux.py (std lib only)."""
import hashlib
import io
import os
import pathlib
import subprocess
import sys
import tarfile
import tempfile
import unittest

import install_linux as installer

SCRIPT = pathlib.Path(installer.__file__).resolve()


def asset(archive: pathlib.Path, binary: pathlib.Path, config: bytes = b"config: example\n", readme: bytes = b"# fixture\n") -> None:
    """Build a release-shaped archive with only files the installer accepts."""
    with tarfile.open(archive, "w:gz", format=tarfile.USTAR_FORMAT) as tf:
        for name in ("docs", "packaging", "packaging/systemd", "packaging/sysusers"):
            info = tarfile.TarInfo(name)
            info.type = tarfile.DIRTYPE
            tf.addfile(info)
        for name, data, mode in (
            ("folder-radio", binary.read_bytes(), 0o755),
            ("config.example.yaml", config, 0o644),
            ("README.md", readme, 0o644),
            ("docs/rest-api.md", b"API reference\n", 0o644),
            ("packaging/systemd/foldercast.service", b"[Service]\nUser=foldercast\n", 0o644),
            ("packaging/sysusers/foldercast.conf", b"u foldercast -\n", 0o644),
        ):
            info = tarfile.TarInfo(name)
            info.size = len(data)
            info.mode = mode
            tf.addfile(info, io.BytesIO(data))
    (archive.parent / "checksums.txt").write_text(
        f"{hashlib.sha256(archive.read_bytes()).hexdigest()} {archive.name}\n")


class InstallTest(unittest.TestCase):
    def _assets(self, root: pathlib.Path, version: str, binary: pathlib.Path,
                config: bytes, readme: bytes) -> pathlib.Path:
        assets = root / f"assets-{version}"
        assets.mkdir()
        asset(assets / f"folder-radio_{version}_linux_{installer.architecture()}.tar.gz",
              binary, config, readme)
        return assets

    def test_unverified_archive_does_not_change_selection(self):
        with tempfile.TemporaryDirectory() as raw:
            root = pathlib.Path(raw)
            assets = self._assets(root, "0.0.1", pathlib.Path("/bin/true"), b"invalid\n", b"# fixture\n")
            payload = assets / f"folder-radio_0.0.1_linux_{installer.architecture()}.tar.gz"
            payload.write_bytes(payload.read_bytes() + b"tampered")
            prefix = root / "prefix"
            prefix.mkdir()
            code = subprocess.call([
                sys.executable, str(SCRIPT), "--prefix", str(prefix), "install",
                "--assets", str(assets), "--version", "0.0.1",
            ])
            self.assertEqual(code, 1)
            self.assertFalse((prefix / "current").exists())

    def test_install_update_rollback_and_unsafe_member(self):
        with tempfile.TemporaryDirectory() as raw:
            root = pathlib.Path(raw)
            binary = pathlib.Path("/bin/true")
            assets = self._assets(root, "1.0.0", binary, b"one\n", b"one\n")
            prefix = root / "prefix"
            prefix.mkdir()
            args = [sys.executable, str(SCRIPT), "--prefix", str(prefix), "install",
                    "--assets", str(assets), "--version", "1.0.0"]
            self.assertEqual(subprocess.call(args), 0)
            current = prefix / "current"
            self.assertTrue(current.is_symlink())
            self.assertTrue((current / "active" / "foldercast").is_symlink())
            self.assertTrue((current / "active" / "folder-radio").is_file())
            first_payload = (current / "active").resolve()
            self.assertFalse((first_payload / "packaging").exists())
            self.assertFalse((first_payload / "docs").exists())

            assets11 = self._assets(root, "1.0.1", binary, b"two\n", b"two\n")
            self.assertEqual(subprocess.call([sys.executable, str(SCRIPT), "--prefix", str(prefix), "install", "--assets", str(assets11), "--version", "1.0.1"]), 0)
            self.assertNotEqual((current / "active").resolve(), first_payload)
            self.assertEqual((current / "previous").resolve(), first_payload)
            self.assertEqual(subprocess.call([sys.executable, str(SCRIPT), "--prefix", str(prefix), "rollback"]), 0)
            self.assertEqual((current / "active").resolve(), first_payload)

            assets12 = self._assets(root, "1.0.2", binary, b"three\n", b"three\n")
            bad = assets12 / f"folder-radio_1.0.2_linux_{installer.architecture()}.tar.gz"
            asset(bad, binary, b"three\n", b"three\n")
            bad.write_bytes(bad.read_bytes() + b"tamper")
            self.assertEqual(subprocess.call([sys.executable, str(SCRIPT), "--prefix", str(prefix), "install", "--assets", str(assets12), "--version", "1.0.2"]), 1)
            self.assertEqual((current / "active").resolve(), first_payload)

            assets13 = self._assets(root, "1.0.3", binary, b"four\n", b"four\n")
            unsafe = assets13 / f"folder-radio_1.0.3_linux_{installer.architecture()}.tar.gz"
            with tarfile.open(unsafe, "w:gz", format=tarfile.USTAR_FORMAT) as tf:
                info = tarfile.TarInfo("../escape.txt")
                data = b"escape"
                info.size = len(data)
                tf.addfile(info, io.BytesIO(data))
            (assets13 / "checksums.txt").write_text(
                f"{hashlib.sha256(unsafe.read_bytes()).hexdigest()} {unsafe.name}\n")
            self.assertEqual(subprocess.call([sys.executable, str(SCRIPT), "--prefix", str(prefix), "install", "--assets", str(assets13), "--version", "1.0.3"]), 1)
            self.assertEqual((current / "active").resolve(), first_payload)

    def test_packaging_allowlist_still_rejects_unknown_file_and_unit_link(self):
        for name, kind, expected in (
            ("packaging/systemd/other.service", tarfile.REGTYPE, "unexpected archive member"),
            ("packaging/systemd/foldercast.service", tarfile.SYMTYPE, "no links"),
        ):
            with self.subTest(name=name, kind=kind), tempfile.TemporaryDirectory() as raw:
                root = pathlib.Path(raw)
                archive = root / "fixture.tar.gz"
                with tarfile.open(archive, "w:gz") as tf:
                    info = tarfile.TarInfo(name)
                    info.type = kind
                    info.linkname = "/bin/true" if kind == tarfile.SYMTYPE else ""
                    tf.addfile(info)
                digest = hashlib.sha256(archive.read_bytes()).hexdigest()
                with self.assertRaisesRegex(ValueError, expected):
                    installer.extract(archive, digest, root, installer.architecture())

    def test_installer_pointer_requires_installer_managed_snapshot(self):
        with tempfile.TemporaryDirectory() as raw:
            root = pathlib.Path(raw)
            prefix = root / "prefix"
            prefix.mkdir()
            store = installer.open_prefix(prefix)
            (prefix / "current").symlink_to(".store/not-a-selection")
            with self.assertRaisesRegex(ValueError, "installer-managed current pointer"):
                installer.selection(prefix, store)


if __name__ == "__main__":
    unittest.main()
