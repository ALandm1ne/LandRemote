# Host access policy

The paired host checks `State.Allows` before issuing frame tags and dispatching ordinary input or lock keys. Enabling remote control grants ordinary input, Winlogon input and the secure attention sequence (SAS) to the authorized paired controller by default. The legacy `--revoke-login` option disables Winlogon input and SAS. After a desktop transition, input requires a fresh capture selection, authorization for the original logon instance, and a new presentation receipt on the verified connection.

| Verified target | Only action that can pass | Required current owner permission |
| --- | --- | --- |
| Winlogon (sign-in, lock screen or UAC secure desktop) | `RequestLoginInput` | `OrdinaryInput` and `UnattendedLogin` |
| Ordinary logged-in desktop | `RequestOrdinaryInput` | `OrdinaryInput` |
| Unknown, changing, conflicting, or unsupported | None | — |

Both positive rows require current pairing and matching evidence. SAS requires a current grant for the presented desktop, enabled Winlogon permission and the audited Session 0 service. Local blocking or revocation denies all input.

## Host authority contract

- Resolve the current grant on the host; never take grants, desktop classification, or evidence from a viewer message. `Peer` is the opaque result of external authentication, not an IP, discovery record, or self-reported name. `Viewer` binds the actual live connection; `Session` binds its verified target host session **instance**, not a reusable Windows session number. Use empty IDs for missing proof. On reconnect, reboot, or session replacement, resolve a new binding; do not copy the old grant to it.
- Publish a coherent `State`. Change its nonzero revision on every change of pairing, permissions, binding, or desktop instance, even when the desktop later looks identical. Never recycle revisions within a binding. If current state or freshness cannot be established (including event loss or revision exhaustion), deny. The trusted verifier must independently establish the channel and target for that revision; copying fields from `State` into `Evidence` is not verification.
- Recheck at use, serialized with revocation and desktop changes; discard queued work from older revisions. A saved `true`, or an old matching state/evidence pair, cannot detect revocation. This pure package is not the authority that supplies freshness or enforces that ordering.

## Controlled human acceptance (future integration only; not run)

Use an owner-approved, locally recoverable test host, test account and viewer. Never interrupt a live session. Record the build and pass/fail for each case without IDs, addresses, keystrokes, or sign-in images.

- [ ] **Cold boot alone:** start with no signed-in user, no helper manually started, and no local unlock. Check the authorized paired viewer at first sign-in; separately confirm an ordinary-only viewer is denied. Record any local intervention as a limitation, not a pass. A successful relock test is not cold-boot evidence.
- [ ] **Relock:** lock an already running test session. With both grants, keep the same viewer window/connection while the human manually signs in. Check that login input stops, nothing is authorized while the target is uncertain, and ordinary input resumes on the verified ordinary desktop. Repeat with remote control disabled and verify both desktops deny input. A replacement session or viewer must not inherit access.
- [ ] **Revocation:** withdraw each permission while in use; the next request and pending old work must fail without a reconnect. Regrant must not revive old evidence. Unpair and try another device at the former address; both must be denied under the old grant.
- [ ] **No credential retention:** use a disposable account and manual entry only. Review storage, telemetry and logs for credential or input-payload recording without copying secrets into evidence; verify reconnect cannot replay sign-in. Do not enable key or screen recording to perform this check.
- [ ] **Screen privacy is separate:** record physical output visibility and recovery in a separate display test. Neither an input allow nor a dark physical screen proves the other property.
