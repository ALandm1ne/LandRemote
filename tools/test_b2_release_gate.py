"""Offline B2 release gate using the production signer and disposable assets."""

import hashlib
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


ROOT = Path(__file__).resolve().parents[1]
VERSION = "0.2.2"
PAYLOAD = b"synthetic B2 installer\x00\xff\r\n"


def sha256(data):
    return hashlib.sha256(data).hexdigest()


class B2ReleaseGate(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        temp = tempfile.TemporaryDirectory(prefix="lr-v022-trackC-w3b-release-", dir=os.getenv("TEMP"))
        cls.addClassCleanup(temp.cleanup)
        cls.root = Path(temp.name).resolve()
        cls.env = dict(os.environ, CGO_ENABLED="0", GOPROXY="off", GOTOOLCHAIN="local",
                       GOWORK="off", GOFLAGS="-mod=readonly -buildvcs=false",
                       GOCACHE=str(cls.root / "cache"), GOMODCACHE=str(cls.root / "modules"),
                       GOTMPDIR=temp.name, TEMP=temp.name, TMP=temp.name, TMPDIR=temp.name)

    def signer(self, *args, reject=None):
        result = subprocess.run(
            [os.getenv("GO") or "go", "run", "./tools/release-sign", *args],
            cwd=ROOT, env=self.env, capture_output=True, text=True, encoding="utf-8", timeout=180,
        )
        if reject is None:
            self.assertEqual(result.returncode, 0, result.stderr)
        else:
            self.assertNotEqual(result.returncode, 0, result.stdout)
            self.assertIn(reject, result.stderr)
        return result.stdout

    def check_release(self, fmt):
        key = self.root / f"{fmt}.pem"
        self.signer("keygen", "-out", key)
        public = self.signer("pubkey", "-key", key).strip()
        release = self.root / f"release {fmt}"
        release.mkdir()
        installer = release / f"LandRemote-B2-Setup-{VERSION}-x64.exe"
        descriptor = release / f"LandRemote-B2-Release-{VERSION}-x64.json"
        sums = release / "SHA256SUMS.txt"
        signature = release / "SHA256SUMS.txt.sig"
        installer.write_bytes(PAYLOAD)
        flags = ["-security-critical"] if fmt == "v2" else []
        self.signer("sign", "-format", fmt, *flags, "-key", key, "-version", VERSION,
                    "-sums", sums, "-out", signature, "-b2-installer", installer)
        self.assertEqual(set(release.iterdir()), {installer, descriptor, sums, signature})
        raw = descriptor.read_bytes()
        # B2Release serializes the layout version under "layout".
        self.assertEqual(json.loads(raw), {
            "schema": 1, "product": "LandRemote", "channel": "official", "version": VERSION,
            "platform": "windows/amd64", "layout": 2, "minimum_reader": 2,
            "installer": installer.name, "size": len(PAYLOAD), "sha256": sha256(PAYLOAD),
        })
        self.assertCountEqual(sums.read_bytes().decode("ascii").splitlines(), [
            f"{sha256(PAYLOAD)}  {installer.name}", f"{sha256(raw)}  {descriptor.name}",
        ])
        envelope = json.loads(signature.read_bytes())
        self.assertEqual(envelope["sums_sha256"], sha256(sums.read_bytes()))

        def verify(version=VERSION, setup=installer, reject=None):
            return self.signer("verify", "-pub", public, "-version", version, "-sums", sums,
                               "-sig", signature, "-b2-installer", setup, reject=reject)

        verified = verify()
        critical = "true" if fmt == "v2" else "false"
        self.assertIn(f"version={VERSION} format=landremote-release-sig-{fmt} security_critical={critical}", verified)
        # Keep the envelope and Base64 encoding valid while changing a signature byte.
        sig = envelope["signature"]
        envelope["signature"] = ("A" if sig[0] != "A" else "B") + sig[1:]
        for path, changed, error in [
            (installer, b"!" + PAYLOAD[1:], "B2 installer does not match signed descriptor"),
            (descriptor, raw + b" ", "invalid B2 release bundle"),
            (sums, sums.read_bytes() + b"\n", "release checksum manifest SHA-256 mismatch"),
            (signature, json.dumps(envelope).encode("ascii"), "release signature does not match"),
        ]:
            with self.subTest(asset=path.name):
                original = path.read_bytes()
                try:
                    path.write_bytes(changed)
                    verify(reject=error)
                finally:
                    path.write_bytes(original)

        # Supply both renamed assets so a missing file cannot satisfy the negative test.
        other = "0.2.3"
        renamed = release / f"LandRemote-B2-Setup-{other}-x64.exe"
        renamed.write_bytes(PAYLOAD)
        (release / f"LandRemote-B2-Release-{other}-x64.json").write_bytes(raw)
        verify(other, renamed, reject="release signature version mismatch")
        self.assertEqual(verify(), verified)

    def test_b2_v1(self):
        self.check_release("v1")

    def test_b2_v2_security_critical(self):
        self.check_release("v2")


if __name__ == "__main__":
    unittest.main()
