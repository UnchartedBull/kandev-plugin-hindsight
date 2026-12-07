# kandev-plugin-hindsight

A Kandev plugin that imports archived Kandev task evidence into Hindsight and
provides workspace-scoped, read-only recall to task agents. Hindsight owns
extraction, consolidation, embeddings and reranking; the only UI is the
per-workspace bank picker in Settings → Integrations.

## Repository layout

```text
server/             Go entrypoint, plugin implementation and backend tests
ui/                 Native settings bundle (plain ES5, host React) and its Node test
scripts/            Package, tooling and release validation
.github/workflows/  Separate CI, package-build and draft-release workflows
manifest.yaml       Plugin identity, capabilities and configuration schema
go.mod / go.sum     Pinned public SDK dependency
.kandev-tooling-ref  Pinned official packaging-tool revision
```

The layout follows [Kandy](https://github.com/kdlbs/kandev-plugin-kandy), including
its hand-written `ui/bundle.js` without a build step.

## Integration

- Startup, periodic scans and task-change events trigger reconciliation.
- The scheduler calls the plugin's **authenticated** Kandev webhook. With Kandev
  authentication enabled it sends a dedicated workspace-viewer account's PAT; with
  authentication disabled, Kandev authorizes the call itself and no PAT is needed.
  Each callback processes a bounded batch (about 15 s) using its live caller
  context. Detached Host reads are not authorized under workspace collaboration;
  events are only wake-up hints, never an ingestion identity.
- Exact Host readers export normal workflow tasks, including failed/cancelled
  archives. Each export holds the request, state, dates, branches, pull requests
  and the dated, attributed conversation: user/agent messages, agent plans and
  clarification questions. Tool calls, thinking, logs and internal IDs are left
  out so the extraction LLM only sees decision evidence. Ephemeral and
  workflowless/private automation conversations are excluded.
- A task has one stable document ID. Sanitized exports, hashes and operation UUIDs
  are saved privately before submission; the export is dropped locally once
  Hindsight completes it. Replays reuse the same UUID; corrections and reopening
  replace the document after the preceding operation finishes. Archived tasks
  whose Kandev revision is unchanged skip the transcript read for up to 24 hours;
  because message edits don't change the task revision, each task is fully
  revalidated daily, and reopened (live) tasks on every scan.
- Acceptance is not completion. A failed operation, or a request Hindsight
  definitively rejects (e.g. 400/413/422), is retried as a replacement with backoff
  (15 minutes doubling to 24 hours), or immediately if the task changes. Transport
  errors, 5xx, malformed 2xx acknowledgements, auth, 404 and throttling keep
  replaying the same operation UUID, so a possibly queued run is never overlapped.
  Cancellation requires operator recovery because stopping work is cooperative.
  Failures are logged per task.
- The `recall` tool selects the bank from Kandev's verified workspace context,
  requires the caller to be able to read task conversations, and checks each
  returned source task against the caller's current access. Facts from deleted
  or inaccessible tasks, or from another instance, are withheld and counted. It
  returns dated source facts, not consolidated observations that could mix task
  audiences.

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
| `instance_id` | Non-secret identity, unique per Kandev installation and never changed: it is part of every Hindsight document ID. A restored copy sharing the same banks needs a different ID. There is deliberately no default. |
| `kandev_url` | Kandev base URL reachable from the plugin, including a proxy prefix if needed. |
| `kandev_pat` | Dedicated viewer account PAT; required only when Kandev authentication is enabled. Stored as secret configuration. |
| `hindsight_url` | Private Hindsight API base URL. |
| `api_key` | Hindsight writer key; stored as secret configuration. |
| `interval_seconds` | Scan interval, default 300; task events wake scans sooner. |
| `allow_insecure_http` | Advanced, default false. Plain HTTP to `localhost`/loopback is always allowed; enable this only for a trusted private network host. |

Then bind workspaces in **Settings → Integrations → Hindsight**. Kandev's workspace
selector picks the workspace; the page lists the banks visible to the writer key
and saves through the native Save bar. **Create bank** creates a bank under the
ID you type, with Hindsight's default settings, and refuses an ID that already
exists. Hindsight has no create-only call, so a bank created elsewhere in the
moment between that check and the write would be reset to defaults; with a
single admin this is theoretical. **Test connection** checks the stored settings, the Hindsight URL and
API key (including retain-replay support) and that the plugin reaches its own
Kandev webhook with the viewer PAT. Only Kandev administrators can use the page.
Each workspace needs its own bank, and unbound or disabled workspaces are neither
exported nor recalled. A binding can be changed until the workspace's first
export; after that its bank is fixed because synchronization records are bound to
it, and only the enable switch stays editable.

Upgrading from 0.1.0 imports the old `banks` configuration once, as already
exported bindings; the old field is ignored afterwards. The upgrade adds admin
actions and a UI bundle, so review the plugin's capability approval again.

Configure banks for the intended shared audience (mission, dispositions) in Hindsight. Keep this bank
separate from unrelated personal/OMP memories. Hindsight/PostgreSQL and small local
retrieval models belong on the agent box; its memory LLM can use the NAS Qwen
endpoint. Gemma is not required. This repository does not deploy those services.

## Build and package

```sh
make fmt
make sdk-check check-format vet test
make build
```

`make build` writes `bin/kandev-plugin-hindsight`. `make check` remains a shorthand
for SDK, formatting, vet and test checks.

Packaging requires an explicit, clean Git checkout of Kandev at the revision in
`.kandev-tooling-ref`, containing `apps/backend` and `pluginsdk`. Point
`KANDEV_TOOLING` at the checkout root, not its backend directory:

```sh
export KANDEV_TOOLING=/path/to/kandev
make package-host
make package
```

`make package-host` builds only the current supported platform; `make package`
builds Linux amd64 and macOS arm64. Both use the official packager and validate
the resulting `kandev-plugin-hindsight-0.2.0.tar.gz` in the repository root.
`make package-file` prints the archive filename.

CI and package builds run separately. The Build workflow uploads the full
installable archive as an artifact. Pushing a matching `v*` tag whose commit is
on `main` runs release validation and creates a **draft** GitHub release; no
automatic version bump, commit or tag is created. Review before publishing.

Install through Kandev's package installer only after review; building does not
install the plugin or change running tasks/services.

## Recovery and limits

Synchronization records and workspace bank bindings (`bindings.json`) live under
`KANDEV_PLUGIN_DATA_DIR/sync`, with directory mode 0700 and file mode 0600.
Pending records hold the sanitized export until Hindsight completes it. Back up
this directory together with PostgreSQL and original Kandev records. Lock files
serialise the overlapping processes of an upgrade.
Kandev removes plugin data on uninstall: preserve it before removal. Do not change
the instance identity or hand-edit an exported workspace's bank without a
deliberate migration; incompatible records fail closed.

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
Documents are bounded to 16 MiB for delivery. Batches process tasks in order per
workspace; a very large archive may take several batches or scans.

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