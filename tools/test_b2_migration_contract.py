"""Independent checks of frozen, synthetic B2 migration input and expectations."""

import hashlib
import json
from pathlib import Path
import unittest


ROOT = Path(__file__).resolve().parents[1]
CORPUS = ROOT / "internal" / "managedstate" / "testdata" / "legacy"
EXPECTED = ROOT / "testdata" / "migration-corpus" / "b2" / "expected.json"


def unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key")
        result[key] = value
    return result


def read(path):
    return json.loads(path.read_text(encoding="utf-8"), object_pairs_hook=unique)


def legacy_result(case):
    """Interpret the fixture independently of production code and serializers."""
    if "file" not in case:
        return False, False, case["release"] != "fresh", False
    try:
        obj = read(CORPUS / case["file"])
    except ValueError:
        return "policy-corrupt"
    if obj["version"] != 1:
        return "schema-too-new"
    allowed = {"paired-controller"}
    if case.get("proof") and case["release"] == "v0.1.x":
        allowed.add("synthetic-historical-controller")
    if not set(obj["policies"]).issubset(allowed):
        return "policy-schema-unknown"
    rows = list(obj["policies"].values())
    control = all(r["revoked"] is False for r in rows)
    login = control and all(r.get("unattended_login", True) is True for r in rows)
    review = any(r.get("unattended_login", True) is None for r in rows)
    review |= any(r != rows[0] for r in rows)
    return control, login, review, any("unattended_login" not in r for r in rows)


class MigrationContract(unittest.TestCase):
    def test_template_integrity(self):
        manifest = read(CORPUS / "manifest.json")
        self.assertEqual(manifest["format"], 1)
        files = {
            p.relative_to(CORPUS).as_posix(): hashlib.sha256(
                p.read_bytes().replace(b"\r\n", b"\n")
            ).hexdigest()
            for p in CORPUS.glob("*/*.json")
        }
        self.assertEqual(manifest["templates"], files)
        self.assertEqual(
            {s["release"] for s in manifest["sources"].values()},
            {"v0.1.x", "v0.2.0", "v0.2.1"},
        )
        self.assertFalse(manifest["sources"]["v01x"]["historical_key_verified"])

    def test_synthetic_identities_and_epoch_precision(self):
        for folder in ("v01x", "v020", "v021"):
            with self.subTest(folder=folder):
                self.assertEqual(read(CORPUS / folder / "device-key.json"), {
                    "version": 1, "device_id": "@DEVICE_ID@", "seed": "@SYNTHETIC_SEED@",
                })
                records = read(CORPUS / folder / "paired-peers.json")["peers"]
                for key, row in records.items():
                    self.assertEqual(key, row["device_id"])
                    self.assertIn(row["role"], ("host", "controller"))
                    self.assertEqual(row["pubkey"], "@" + row["role"].upper() + "_PUBLIC@")
                    self.assertIs(type(row["revoked"]), bool)
                    self.assertGreater(row["paired_at"], 0)
        host = read(CORPUS / "v020" / "paired-peers.json")["peers"]["@HOST_ID@"]
        repaired = read(CORPUS / "v021" / "paired-peers.json")["peers"]["@CONTROLLER_ID@"]
        self.assertEqual((host["revoked"], host["revoked_epoch"]), (True, 2**53 + 1))
        self.assertEqual((repaired["revoked"], repaired["revoked_epoch"]), (False, 2**64 - 2))

    def test_policy_truth_table(self):
        data = read(EXPECTED)
        self.assertEqual(data["canonical_key"], "paired-controller")
        self.assertEqual((data["canonical_count"], data["legacy_alias_count"]), (1, 0))
        cases = data["cases"]
        self.assertGreaterEqual(len(cases), 16)
        self.assertEqual(len({c["name"] for c in cases}), len(cases))
        for case in cases:
            with self.subTest(case=case["name"]):
                expected = case.get("error") or (
                    case["control"], case["login"],
                    case.get("review", False), case.get("inherited", False),
                )
                self.assertEqual(legacy_result(case), expected)


if __name__ == "__main__":
    unittest.main()
