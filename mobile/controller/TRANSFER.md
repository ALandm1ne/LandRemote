# Mobile file transfer v2

Android and iOS use `Client.Request(string)` with one UTF-8 JSON object per call. The existing `NewClientWithSecrets` signature, `status` response and event stream stay unchanged. Poll `transfer_status` for progress. Run directory queries off the UI thread and keep rendering video, acknowledging frames and responding to foreground challenges.

## Opt in before desktop control

```jsonl
{"command":"set_transfer_enabled","enabled":true}
{"command":"connect","peer":"<paired-host-id>","read_only":false,"control_mode":"desktop"}
{"command":"transfer_status"}
```

The first call returns `{"ok":true}`. The default is off. The next desktop control connection consumes this choice when it reserves the session, even if negotiation later fails. Read-only connections ignore it and leave it pending. Use `{"command":"set_transfer_enabled","enabled":false}` to withdraw a pending choice. Changes during a connection or peer management return `busy`. Nothing is persisted as a preference.

Wait for `available:true`. The controller opens `landremote-transfer-v2` only after agreement on v2 in Hello, Ready, Offer and Answer, plus authenticated video and input path proofs. Transfer shares the existing ordered, reliable SCTP association with input and optional display. Clipboard and lazy clipboard files remain disabled. A host can decline transfer while keeping video and input working. If it declines in Ready or Answer, reconnect with a fresh opt-in after enabling host sharing. A host can also revoke and restore availability on an already negotiated channel.

## Browse the PC

```jsonl
{"command":"transfer_list_dir"}
{"command":"transfer_list_dir","path":"D:"}
{"command":"transfer_list_dir","path":"D:/Photos"}
```

```json
{"ok":true,"entries":[
  {"name":"2026","path":"D:/Photos/2026","is_dir":true,"size":0,"mod_time":"2026-01-02T03:04:05Z"},
  {"name":"lake.jpg","path":"D:/Photos/lake.jpg","is_dir":false,"size":1248,"mod_time":"2026-01-02T03:04:05.123Z"}
]}
```

Omitting `path` or sending `""` lists available drives, falling back to the profile root on single-root hosts. Pass the returned `path` back unchanged. A drive entry uses `"D:"` for both `name` and `path`. Paths use forward slashes. A relative path starts at the host user's profile. UNC paths, parent traversal and reserved staging names are rejected. `size` is an integer byte count. `mod_time` is UTC RFC 3339 with optional fractional seconds. The zero time `0001-01-01T00:00:00Z` means unknown.

The synchronous call follows v2 page cursors and returns an array, including `[]` for an empty directory. Only one listing may run per connection. The deadline is 10 seconds for the whole listing, with at most 10,000 scanned names and an 8 MiB response. A failed page fails the entire request. Refresh after a mutation.

## Queue one file per request

```jsonl
{"command":"transfer_upload","local_path":"/app/cache/lake.jpg","remote_dir":"D:/Photos","conflict":"rename"}
{"command":"transfer_download","remote_path":"D:/Photos/lake.jpg","local_path":"/app/documents/received.jpg","conflict":"overwrite"}
```

Replace the example paths with actual absolute app-accessible paths. Each accepted request returns immediately with a fresh opaque string ID, for example `{"ok":true,"task_id":"17399304502124873319"}`. Keep this as a string even if the platform supports 64-bit integers. Acceptance means queued. Opening the file, hashing, checking permissions and publishing the destination happen asynchronously.

- For uploads, supply a readable, seekable regular file. Copy Android `ContentResolver` or iOS security-scoped content to an app file first. Keep it unchanged and accessible until the task finishes. The PC receives its basename. Omitting `remote_dir` or sending `""` targets the host profile. Choose a drive or folder to upload elsewhere.
- For downloads, supply the complete destination filename in an existing writable directory. It may differ from the PC filename. Only the requested remote basename and conflict policy are accepted from the sender. The local path and any local collision suffix stay private. Export the completed file to the platform picker or photo library after checking the resolved `local_path`.
- Both directions require `conflict`. `rename` preserves the existing file and adds a numbered suffix, `overwrite` replaces a regular file after verification, and `skip` preserves the existing file and ends in state `skipped`.
- Use filenames compatible with the desktop engine, up to 240 UTF-8 bytes per component. Paths are limited to 4096 UTF-8 bytes. The encoded download pull must also fit the 4096-byte v2 text frame. Raw URI strings are rejected.

## Poll and cancel

```json
{"command":"transfer_status"}
```

```json
{"ok":true,"available":true,"tasks":[
  {"task_id":"17399304502124873319","direction":"download","name":"lake.jpg","remote_path":"D:/Photos/lake.jpg","local_path":"/app/documents/received.jpg","total_bytes":1248,"done_bytes":0,"state":"running","error":""}
]}
```

`available` requires a live foreground control session, a bound channel and the host's current file grant. Before connection or after disconnect the reply is `{"ok":true,"available":false,"tasks":[]}`. The list is session-local and ordered by submission. One worker processes files serially. Up to 64 active and recent tasks are retained. The oldest terminal task is evicted when needed. A duplicate active checkpoint or a full queue returns `busy`.

- `direction` is `upload` or `download`. `name` is the source basename. Upon success, the destination path field reflects any collision rename.
- `total_bytes` and `done_bytes` are integer byte counts. A zero total can mean preparation is in progress or the file is empty. Only `completed` confirms successful publication.
- `state` is `queued`, `running`, `completed`, `skipped`, `canceled` or `failed`. The last four are terminal. `error` is empty except for failed tasks, which report `transfer_failed`, `transfer_timeout` or `transfer_unavailable`. No raw I/O diagnostics are exposed.

```json
{"command":"transfer_cancel","task_id":"17399304502124873319"}
```

`{"ok":true}` acknowledges the cancellation request. Poll until terminal. An already published file cannot be rolled back. Unknown or terminal IDs return `task_not_found`. Explicit cancellation of an active stream requests checkpoint deletion. Canceling a queued job removes it from consideration before it starts.

## Resume and storage

Retry an interrupted operation with the same pairing, direction, local path, normalized remote path and policy. Reconnect and opt in again if the session ended. The retry gets a new native task ID and reuses the wire checkpoint ID. Changing the app's staging path creates a different checkpoint. There is no automatic retry or background transfer.

The desktop and mobile engines prehash the source, exchange a verified prefix length and SHA-256 proof, then send 12 KiB binary chunks with a 64-chunk disk window. An invalid checkpoint or mismatched prefix restarts from zero. Downloads use a private `.landremote-*.part` and JSON sidecar in the destination directory. The receiver rechecks the final SHA-256 on disk before atomic rename. Allow room for the staged file alongside any existing destination. Disconnection or revocation can leave a verified partial for a retry. Keep both artifacts together. Explicit cancellation and successful publication clean up staging.

## Errors

Each failure reply has exactly the form `{"ok":false,"error":"invalid_request"}`. Keys and argument types are strict. Extra keys, duplicate keys, null arguments, invalid paths or policies and requests over 65,536 bytes produce `invalid_request`. Other immediate errors are `closed`, `busy`, `transfer_unavailable` and `task_not_found`. Directory listing can additionally return `transfer_timeout`, `invalid_response`, `limit_exceeded` or a validated protocol error (`path_outside_root`, `already_exists`, `not_found`, `not_empty`, `invalid_name`, `permission_denied`, `invalid_request` or `io_error`). Map codes to localized messages. Treat paths in successful listings and task snapshots as private user data.
