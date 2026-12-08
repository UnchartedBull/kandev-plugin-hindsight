# kandev-plugin-hindsight

> [!CAUTION]
> **This plugin is entirely vibe coded.** Every line was written by AI coding
> agents and reviewed by other AI models, not by a human who read it all. It has
> automated tests, but it has **never been run against a live Kandev or Hindsight
> instance**. It reads your task conversations and sends them to another service.
> Read the code, test it on disposable data, and don't trust it with anything you
> can't afford to lose or leak.

Give your Kandev agents a memory. This plugin copies archived Kandev tasks
(the request, the conversation, the decisions and what failed) into a
[Hindsight](https://hindsight.ai) memory bank, and gives task agents a read-only
`recall` tool to search it.

- **Archive in, memory out.** Archived tasks, including failed and cancelled ones,
  are exported once and refreshed when they change. Hindsight does the fact
  extraction, embeddings and reranking.
- **One bank per workspace**, chosen in **Settings → Integrations → Hindsight**.
- **Scoped recall.** Agents only see facts from tasks they can still read in their
  own workspace.

## Quick start

1. Run Hindsight with retain-replay support (see [Requirements](#requirements)).
2. In **Settings → Plugins → Install plugin → From URL**, paste the package URL
   from the [latest release](https://github.com/UnchartedBull/kandev-plugin-hindsight/releases/latest),
   e.g. `https://github.com/UnchartedBull/kandev-plugin-hindsight/releases/download/v0.3.3/kandev-plugin-hindsight-0.3.3.tar.gz`.
   **Upload file** works too with a package you built yourself.
3. Fill in **Settings → Plugins → Hindsight Task Memory**:

   | Field | What to enter |
   | --- | --- |
   | Hindsight URL | Hindsight API base URL. Plain HTTP is fine for `localhost`. |
   | Hindsight API key | Writer key. Stored as a secret. |
   | Kandev URL | Kandev base URL reachable from the plugin, including any proxy prefix. |
   | Viewer account PAT | Token of a dedicated non-admin account with viewer access to the bound workspaces. Leave empty when Kandev authentication is off. Stored as a secret. |
   | Instance ID | A name for this Kandev installation, e.g. `homelab-kandev`. It is part of every Hindsight document ID: keep it unique and never change it. A restored copy that shares the same banks needs a different ID. |
   | *Advanced:* Scan interval | Seconds between scans, default 300. Task events trigger scans sooner. |
   | *Advanced:* Allow plain HTTP | Only for a trusted private network host; secrets travel unencrypted. |

4. Open **Settings → Integrations → Hindsight**, pick a workspace, then pick or
   create a bank and save. **Test connection** there checks the settings, the
   Hindsight key and that the plugin can reach Kandev with the PAT. Only Kandev
   administrators can use this page.

## Status in the top bar

Once a workspace has a bank, a 🧠 chip appears next to Kandev's CPU indicator.

- **Board and task lists:** the dot turns amber or red when tasks are retrying or
  failing. The popup shows export counts, the last scan, a **Scan now** button and
  the tasks that need attention, and refreshes every few seconds while open.
  Administrators can run **Test connection** there too.
- **Task view:** the popup shows this task's export state and, when opened,
  related memories from earlier tasks (one Hindsight recall per opening).

Any workspace member sees the counts. Task titles, errors and memories go through
the same check as the `recall` tool: the caller needs conversation-read access, and
each source task is rechecked, so deleted or unreadable tasks only show up as a
hidden count. Problem lists are kept in memory and refill on the next scan after a
restart.

## Banks

- A workspace's bank can change until its first export. After that it is fixed,
  because the sync records are bound to it; only the enable switch stays editable.
- Disabled or unbound workspaces are neither exported nor recalled. Disabling works
  even while Hindsight is unreachable, and stops an export that is in progress.
- **Create bank** makes a bank with Hindsight's default settings under the ID you
  type, and refuses an ID that already exists. Hindsight has no create-only call,
  so a bank created elsewhere in the instant between that check and the write would
  be reset to defaults. With one admin this is theoretical.
- Configure a bank's mission and dispositions in Hindsight. Keep task memory apart
  from unrelated personal memories.

## Requirements

- Kandev 0.107.0 or newer. Go 1.26+ and Node for development.
- A Hindsight API whose `/openapi.json` advertises a caller-supplied retain
  `operation_id`; the plugin checks before writing anything. Also set:
  - `HINDSIGHT_API_OPERATION_RETENTION_DAYS=0`, so interrupted submissions stay
    replayable;
  - `HINDSIGHT_API_FAIL_ON_EXTRACTION_ERRORS=true`, so dropped facts fail the
    operation instead of hiding behind "completed".
- Grant the installed plugin exact workspace reads for tasks, sessions, messages
  and workflows. Don't disable collaboration to get around authorization.
- Keep the Hindsight writer key away from coding agents. One shared upstream key
  is not a per-bank permission boundary.

## How it works

```mermaid
flowchart LR
  K[Kandev archive] -->|scan or task event| W[Plugin webhook<br/>viewer PAT]
  W -->|sanitized export| H[(Hindsight bank)]
  A[Task agent] -->|recall| P[Plugin]
  P -->|workspace bank| H
  P -->|recheck access| K
```

- **Reconciliation.** Startup, scans and task events call the plugin's own
  authenticated webhook, so every Kandev read runs with a live caller. Each call
  handles a batch of about 15 seconds. Events only wake scans; they are never trusted
  as data.
- **What gets exported.** The request, state, dates, branches, pull requests and the
  dated, attributed conversation: user and agent messages, plans and clarification
  questions. Tool calls, thinking, logs and internal IDs are left out. Ephemeral
  and private automation conversations are skipped.
- **Identity and replay.** Each task has one stable document ID. The sanitized
  export and its operation UUID are saved locally before submission and dropped once
  Hindsight completes it. Unchanged archived tasks skip the transcript read for up
  to 24 hours; reopened tasks are re-read on every scan.
- **Failures.** Network errors, 5xx, auth errors, throttling and ambiguous replies
  resend the same operation UUID, so nothing runs twice. A failed operation or a
  definite rejection (400/413/422) is retried as a replacement with backoff from
  15 minutes up to 24 hours, or immediately when the task changes. A cancelled
  operation needs an operator.
- **Recall.** The bank comes from Kandev's verified workspace, never from the agent.
  The caller must be able to read task conversations, and each returned task is
  rechecked against the caller's current access. Facts from deleted, inaccessible
  or foreign tasks are withheld and counted. Results are dated source facts, not
  blended summaries.

Kandev stays the source of truth. Archiving, finishing a workflow, merging a PR and
deploying are different things, and memory is not proof of any of them. Save review
and validation evidence in Kandev **before** archive cleanup; the plugin can't
recover deleted worktree files.

## Limits and recovery

- Sync records and `bindings.json` live in `KANDEV_PLUGIN_DATA_DIR/sync` (mode 0700,
  files 0600). Back them up with Hindsight's PostgreSQL. Kandev deletes plugin data
  on uninstall, so copy it first.
- Changing the instance ID or hand-editing an exported workspace's bank needs a
  deliberate migration; mismatched records fail closed.
- Reads are bounded (200 rows per page, 5,000 entries or 8 MiB per snapshot) and
  documents to 16 MiB. Oversized data fails rather than being truncated. A large
  archive takes several scans.
- Sanitization strips known credential formats, private reasoning blocks and both
  configured tokens. It is not a data-loss-prevention system: only bind workspaces
  whose content suits the bank's audience.
- Deleting a source task doesn't purge its memories, but recall hides them. Privacy
  deletion and backup retention are up to you.
- Recall is offered to `kanban-task` and `office-task` agents only. External MCP
  workspace tools are not advertised because of an upstream caller-context issue.

## Development

```sh
make check            # SDK check, gofmt, vet, Go race tests, UI tests
make build            # bin/kandev-plugin-hindsight

export KANDEV_TOOLING=/path/to/kandev   # clean checkout at .kandev-tooling-ref
make package          # Linux amd64 + macOS arm64, verified with Kandev's plugin-package-verify
```

```text
server/             Go plugin and tests
ui/                 Settings page and top-bar bundle (plain JS, host React) and its Node test
.github/workflows/  ci.yml on PRs; release.yml on main runs CI, then the approval-gated publish
manifest.yaml       Identity, version, capabilities, actions and settings schema
```

The layout follows [Kandy](https://github.com/kdlbs/kandev-plugin-kandy).

### Releases

Bump `version` in `manifest.yaml` in a PR. After it merges, the Release workflow runs
CI again on `main`, then waits for approval in the `release` environment before it tags
`vX.Y.Z` and publishes a GitHub release with the verified package and its `checksums.txt`.
Merges that leave the version unchanged, or whose version is already released,
don't publish. Publishing never installs or upgrades the plugin in Kandev.

## References

- [Kandev plugin authoring](https://github.com/kdlbs/kandev/blob/main/docs/public/plugins-authoring.md) and [manifest](https://github.com/kdlbs/kandev/blob/main/docs/public/plugins-manifest.md)
- Hindsight [retain](https://hindsight.ai/oss/developer/api/retain), [operations](https://hindsight.ai/oss/developer/api/operations) and [configuration](https://hindsight.ai/oss/developer/configuration)
