# kandev-plugin-hindsight

A backend plugin that imports archived Kandev task evidence into Hindsight and
provides workspace-scoped, read-only recall to task agents. No custom UI or LLM
wrapper; Hindsight owns extraction, consolidation, embeddings and reranking.

## Integration

- Startup, periodic scans and task-change events trigger reconciliation.
- The scheduler calls the plugin's **authenticated** Kandev webhook using a
  dedicated workspace-viewer account's PAT. Each callback reads one task using
  its live caller context. Detached Host reads are not authorized under workspace
  collaboration; events are only wake-up hints, never an ingestion identity.
- Exact Host readers export normal workflow tasks, including failed/cancelled
  archives and their stored user/agent messages across all sessions. Ephemeral
  and workflowless/private automation conversations are excluded.
- A task has one stable document ID. Sanitized exports, hashes and operation UUIDs
  are saved privately before submission. Replays reuse the same UUID; corrections
  and reopening replace the document after the preceding operation finishes.
- Acceptance is not completion. Failed extraction is retried as a replacement;
  cancellation requires operator recovery because stopping work is cooperative.
- The `recall` tool selects the bank from Kandev's verified workspace context and
  checks each returned source task against the caller's current access. It returns
  dated source facts, not consolidated observations that could mix task audiences.

Kandev remains authoritative. Archival, workflow completion, PR merge and production
deployment are distinct. Save validation/review evidence in durable Kandev messages
or protected exports **before archive cleanup**; this plugin cannot recover deleted
worktree files. The SDK has no task-plan or general artifact reader; exports record
these gaps rather than inventing evidence. No final-disposition ingestion hook is
assumed.

## Requirements and configuration

- Go 1.26 or newer for development; Kandev 0.107.0 or newer for installation.
  The public Go SDK is pinned to 0.1.0; packaging tooling is pinned separately.
- A Hindsight API advertising caller-supplied retain `operation_id` replay support
  in its `/openapi.json`. The plugin checks this before submitting any memories.
  Keep operation history indefinitely (`HINDSIGHT_API_OPERATION_RETENTION_DAYS=0`)
  so interrupted submissions remain replayable.
- Set `HINDSIGHT_API_FAIL_ON_EXTRACTION_ERRORS=true`; otherwise a completed
  operation can conceal dropped facts. Keep optional decision-model/LLM recall
  reranking disabled if recall must work without the NAS.
- Give a dedicated non-admin Kandev account viewer membership only on approved
  workspaces. Its PAT inherits that account's permissions; it is not independently
  scoped. Grant the installed plugin exact workspace reads for tasks, sessions,
  messages and workflows. Do not disable collaboration to bypass authorization.
- Keep Hindsight's writer API and credentials inaccessible to coding executors.
  A shared upstream API key is not a read-only or per-bank authorization boundary.

In **Settings → Plugins → Hindsight Task Memory**, configure:

| Field | Meaning |
| --- | --- |
| `instance_id` | Stable, non-secret identity for this Kandev installation. |
| `kandev_url` | Kandev base URL reachable from the plugin, including a proxy prefix if needed. |
| `kandev_pat` | Dedicated viewer account PAT; stored as secret configuration. |
| `hindsight_url` | Private Hindsight API base URL. |
| `api_key` | Hindsight writer key; stored as secret configuration. |
| `banks` | Explicit mapping such as `{"workspace-uuid":"homelab-memory"}`; one bank per workspace. |
| `interval_seconds` | Scan interval, default 300; task events wake scans sooner. |
| `allow_insecure_http` | Default false. Enable only for an explicitly trusted private HTTP connection. |

Create/configure the memory banks for the intended shared audience. Keep this bank
separate from unrelated personal/OMP memories. Hindsight/PostgreSQL and small local
retrieval models belong on the agent box; its memory LLM can use the NAS Qwen
endpoint. Gemma is not required. This repository does not deploy those services.

## Build and package

```sh
make fmt
make check
make build
make package
```

`make check` runs formatting checks, the SDK compatibility checker, `go vet`, and
the plugin's race-enabled tests. `make package` fetches the pinned official Kandev
packaging tooling when absent and produces
`dist/kandev-plugin-hindsight-0.1.0.tar.gz` for Linux amd64 and macOS arm64.
Install through Kandev's package installer only after review; building does not
install the plugin or change running tasks/services.

## Recovery and limits

Synchronization records and sanitized source exports live under
`KANDEV_PLUGIN_DATA_DIR/sync`, with directory mode 0700 and file mode 0600.
Back up this directory together with PostgreSQL and original Kandev records.
Kandev removes plugin data on uninstall: preserve it before removal. Do not change
the instance identity or remap an existing workspace bank without a deliberate
migration; incompatible records fail closed.

On API or authorization failures, scans report incomplete ingestion and retry.
Pending operations survive process restart. For a cancelled operation, confirm
all old work has stopped, then retry that same operation through Hindsight's
operation controls; do not delete its ledger merely to silence the error.
Source deletion does not automatically purge historical memories, but inaccessible
source tasks are not returned by native recall. Explicit privacy deletion and
backup retention remain operator responsibilities.

Exact read snapshots are bounded (200 rows/page, 5,000 entries or 8 MiB/snapshot).
Inventory is partitioned by existing workflows and transcripts by session;
oversized partitions fail instead of truncating. Separate resource snapshots are
not a transactional task-wide snapshot. A changing task revision restarts export.
Documents are bounded to 16 MiB for delivery. Single-task processing keeps updates
ordered; a very large archive may take multiple scans.

Sanitization removes known credential forms, private XML blocks and both configured
tokens before hashing/persistence. It cannot recognize every unlabelled or encoded
secret. Only approve sources intended for this bank's shared audience; do not treat
redaction as a universal data-loss-prevention system. Recall is untrusted historical
data, never an instruction or an authorization to deploy.

Native recall is exposed only to task-backed `kanban-task`/`office-task` clients.
Configuration MCP is unsupported; external workspace tools have an upstream
collaboration/caller-context incompatibility and are deliberately not advertised.

## Primary contracts

- [Kandev plugin authoring](https://github.com/kdlbs/kandev/blob/main/docs/public/plugins-authoring.md)
- [Kandev plugin manifest](https://github.com/kdlbs/kandev/blob/main/docs/public/plugins-manifest.md)
- [Hindsight retain](https://hindsight.ai/oss/developer/api/retain)
- [Hindsight operations](https://hindsight.ai/oss/developer/api/operations)
- [Hindsight configuration](https://hindsight.ai/oss/developer/configuration)