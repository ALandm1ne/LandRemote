# B2 offline migration corpus

The hand-written UTF-8 templates in `internal/managedstate/testdata/legacy` use runtime placeholders. The Go tests generate fresh disposable identities in memory. No fixture contains a seed, credential or private state. The manifest hashes cover the template bytes with repository line endings normalized to LF. `expected.json` is an independent truth table, consumed by both the Go reader tests and the Python contract.

The reference for these cases is the December 27 Topic 02 work order §4.2 and its referenced B2 design §§3.4–3.5 and 4.7. The synthetic v0.1.x alias exercises an adapter with a test-only scope proof. It has no release provenance. Unknown aliases fail closed. The v0.2.0 and v0.2.1 cases exercise the documented v1 envelope, control inheritance, login denial, historical epochs above the safe JSON integer range, and re-pairing. None of these cases attests to an installer or a historical binary.

The Go suite replays the phases against a fault-injecting store and verifies committed content with the ordinary generation reader. The Windows store suite separately exercises NTFS. A real upgrade still requires release-specific sample evidence, a trusted approval, an independent SCM and credential owner, cross-account ACL and login checks, and the interrupted-upgrade VM matrix. Keep unresolved provenance under review.
