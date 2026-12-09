# enkeep memory

[Documentation](../README.md) · [Source](../../extensions/enkeep-memory/)

This extension learns about you from what you do in Persona, so that the assistant works more smoothly with you and
understands you better. It keeps six facets, all equally important, and a card for each person you deal with:

| Facet | What it keeps | Where it is used |
| --- | --- | --- |
| How you work with the AI | what you ask of the AI, corrections, how you want reports and questions | the assistant's per-turn instructions (what holds everywhere); agent project context (what holds in a project) |
| How the AI works with machines and tools | approaches, pitfalls and their way round, boundaries, per machine or tool | a look-up skill the assistant loads when it touches that machine or tool; agent project context |
| Your default judgements | at a kind of fork, what you usually choose over what, and why | the per-turn instructions; agent project context; a suggestion when the assistant asks you |
| How you handle kinds of tasks | your way of doing a kind of task, and why | the per-turn instructions (what holds everywhere); agent project context; `enkeep_recall` |
| Your world | facts, who is responsible for what, relations, commitments | `enkeep_recall`; open commitments and a names index in the per-turn instructions; agent project context; the knowledge base |
| You as a person | role, current work, goals, preferences you stated | the per-turn instructions; inbox drafting |
| People you deal with | facts, your own words about them, labelled inferences, commitments either way | people pages (see below); a communication tip for inbox drafting |

Each entry rests on quoted lines a program checks against the original, names the moment the assistant acts
differently because of it, and is counted by how often the kind of situation came up on the days you were active.
You can pin, edit, delete (it is not made again) or mark any entry right or wrong on the plugin page; wrong takes it
out of everything the assistant reads at once.

It is the long-term layer: it reads each day once, the next morning, and keeps what holds over days. What was decided
an hour ago or which task is running is the hub's to bring back after a conversation is compacted, not this
extension's. Which content goes where, and the contract with the hub, are in
[exits](../../extensions/enkeep-memory/docs/exits.md).

## Looking things up and taking a wrong line out

- `enkeep_recall {"query": "…"}`: the assistant or an agent looks up what was curated about a person, a project, a
  system or a kind of task. The per-turn instructions keep only what holds everywhere and names; the rest is here.
  Only counts are kept (calls per day, empty answers), never the query.
- `enkeep_mark_wrong {"ids": [...], "reason": "…"}`: the assistant takes out a line that is plainly not your rule
  (a task prompt or a test prompt taken for your words) without a card on your phone. It is recorded as the
  assistant's, with the reason; mark it right on the plugin page to bring it back.
- Lines Persona typed into an agent session (task prompts, relays), test prompts and pasted material are not taken as
  your words.

## Requirements

- A hub from build `202611121555` on: data-directory instructions, skills, project and inbox context with read-back,
  the read-only assistant memory, question history paging with decision fields, and folded agent work with error
  counts.
- Scopes: `kb.read`, `kb.write`, `models`, `assistant.read`, `agents.read`, `todos.read`, `notify`, `assistant.ask`,
  `assistant.memory.read`. A scope you do not grant is a source the extension goes without; the sources card says so.
- A model for it under Settings › Model configuration. The extension never sees the key. On a hub whose
  `model.complete` takes `models`, each call tries `model_primary` first and, when it fails, `model_long` or
  `model_short` by the call's estimated size (`model_long_above`); `model_route: purpose` keeps every call on the
  purpose's model. `enkeep_rerun_status` shows the calls per model and the fallback rate
  ([model routes](../../extensions/enkeep-memory/docs/model-routes.md)).

## Sources

It reads, through the hub only: your chats with the assistant, other agents' sessions (their text and folded work; a
tool segment is opened only when a sign of friction points at it, such as an error followed by a retry or a
correction), the cards agents raised and how you answered them, to-dos and their decisions, your "about me" notes,
the assistant's memory, and the knowledge base's connected sources (chats, mail, code review, documents, meetings,
recordings). On install it replays up to 90 days of your history (`backfill_days`), oldest first, before it writes
anything for the assistant. A source you do not have is shown as missing on the sources card; nothing fails.

## Privacy boundaries

- Emotion, finance, health and family content is not extracted unless you turn its category on (per category). Even
  then it reaches only your own plugin page and knowledge base, never anything the assistant reads every turn, a
  skill, an agent's context or the inbox.
- Before learning anything about people from chit-chat, each line is attributed to you, to one person of that
  conversation, or to nobody; unattributed lines teach nothing about anyone. Per-source attribution checks on the
  check page can stop a source from teaching people and relations.
- People cards keep facts, your own words, inferences (always labelled, with their basis) and commitments apart.
  Evaluations and inferences never go into a draft sent to someone: the inbox gets only a communication tip, and the
  lines a draft must never repeat. People pages carry all four parts; the hub keeps evaluations and inferences out
  of the conversations that write to other people for you (inbox drafting, the Lark agent, conversations an
  extension opens), so this version needs a hub with that filter. The filter does not cover a conversation reading
  the profile file with its own file tools, an extension's own tools, or a paraphrase.
- Credentials, tokens and connection strings are never extracted.
- Everything stays in your own hub: the extension's data directory and your knowledge base.

## The plugin page

A start card (per facet: what is in use, what is building up, which source is missing), a sources card (read volume,
attribution checks), three skippable first-run questions, the facets and the people cards, switches K1–K20 (per
category, per fork type and per source where they apply), a check page, and whether each exit reached the assistant
(the hub's read-back). A weekly report goes to your devices when something changed.

## Reading days again

After the model was down, or when the extraction prompt changed, past days can be read again with the current
prompt. Ask the assistant (or an Agent) to call `enkeep_rerun` with the first and last day; `enkeep_rerun_status` shows
progress. The days run one at a time in the background, each at most once per prompt version, at most 31 days per
call. The `rerun_range` setting does the same and still works. With `force: true` the days are read again even if
they were already read with the current prompt, for a day that lost a unit to a model error; what was read before is
reused and only the rest calls the model. A unit the model cannot read keeps its day open: the day waits and runs again
from where it stopped, as when the model is away. When the hub holds the model's connection (busy or out of quota) a
call waits for the hold and asks again; a unit still held goes back to the queue, its day stays open, and nothing is
counted as failed. A rerun also reads the agent sessions earlier passes found, though their runtime no longer lists
them, and adds to what the day admitted rather than replace it. On a hub with session history, every pass also lists
the day's archived, finished and offline sessions (scheduled runs left out); `enkeep_rerun_status` names the days,
machines and sources the history could not list in full, or says the hub has none.

## Daily pass build performance and progress logs

The daily pass builds one model request per admitted unit part before dispatching the concurrent
prefetch calls. Since 0.7.7 the request build is linear in the day's text plus the chat membership
rather than repeating full text normalization for every member of large group chats: the canonical
form of the assembled shown-line body is computed once per request and each member name once, with
the same matching rules as before (canonical speaker match, a two-rune minimum for body name
matches, NFKC/case/punctuation-insensitive comparison). The compact ledger digest injected into
daily requests is memoized by the ledger file's modification time and size, so the ledger state
file is read and parsed at most once per change instead of once per request part. Prefetch also
computes the durable Done key from the shared line signature before serializing the full request,
so parts already digested are skipped without building JSON or hashing the request. These changes
keep every built request byte-identical to 0.7.6 for the same inputs (the Done key and the model
request key are unchanged), while removing the repeated normalization and parse work.

The previously silent request-build phase now emits sanitized progress lines (counts of units,
parts, skipped-done and unique calls plus elapsed seconds; never message text or names): a
read-and-triage boundary line in `RunDaily`, throttled `prefetch-build progress` lines (every 50
units or 15 seconds), a `prefetch-build done` summary, and the `prefetched …` summary with both
the call phase and build elapsed times (since 0.7.19, the upfront `prefetch-build progress` /
`prefetch-build done` phase is replaced by streaming Stage-2 progress and the `prefetched …`
summary with appended peak watermarks). The existing end-of-day line keeps the per-stage wall
times (read/triage, digest, consolidate, signals/exits).

Since 0.7.9, the recording-unit entity lexicon (`buildRecordingLexicon`) uses an inverted single
pass over live entries (`scoreRecordingProjects`) so each entry blob and each project/contact term
is NFKC-normalized at most once per build while producing byte-identical output for any given
state. Because the lexicon depends only on persisted state rather than the individual unit,
`RunDaily` computes it at most once at Stage 2 entry (only when admitted units include a recording)
and shares that pre-digest snapshot across concurrent prefetch and sequential digestion (and across
`Workers == 1` and `Workers > 1`), preventing mid-run 1 KiB cutoff rank flips from invalidating
prefetched recording calls. Hub persisted keys (`Done`, raw archives, cursors, reruns) do not
include the lexicon; offline/evaluation model caches (`-cache` / `-model-dir`) hash the full
request user payload, so replaying an older `Workers == 1` offline cache may see a one-time miss on
affected recording units with no steady-state regression.

## Read-refusal isolation and daily failure backoff

Since 0.7.8, a platform read refusal on one conversation or entity (`bad_request`, `forbidden`,
`permission_denied`, `refused`, `conversation_deleted`, or `not_found` on `assistant.messages`)
wraps the original `*ext.Error` with `ErrReadRefused`. The curator logs only the unit id and fixed
protocol error code (never platform message text, titles, or bodies) and increments
`read_refused_skipped`. In the fast path, skipped conversations are left unmarked in `FastSeen` so
later same-day fast ticks retry them while other conversations advance normally. Because the
platform also reports transient logical refusals (`missing_generation`, `unavailable`) with
`Code: "bad_request"`, the scheduled daily pass retries the first two attempts that encounter any
refusal under backoff (5m, then 15m) before accepting skips on the third attempt, and always leaves
the day open as a failure whenever `refusedSkipped >= 3 && refusedSkipped > len(units)`. Once a
daily pass accepts skips and finishes the day, those skipped conversations are not auto-retried for
that day: private-segment messages are already contained in their parent logical conversation
without loss, and other refusals can be re-read manually via `enkeep_rerun`. Network, timeout,
offline (`ErrAway`), `conversation_busy`, `rate_limited`, `queue_full`, and `invalid_params` errors
are not mapped to `ErrReadRefused` and keep their existing failure/pause semantics unchanged.

When a scheduled daily pass (`period == yesterday`) fails for a non-paused error, `RunDaily` defers
acquiring the `Done` and `Items` sidecars until after the read stage and refusal guards pass
(avoiding unnecessary `items-v3.json` loads and rewrites on read-stage failures), and the scheduler
applies per-day exponential backoff (`5m → 15m → 30m → 60m → 120m`, capped at 2 hours) that clears
on completion, `daily_at` changes, or unpausing `pause_background`. Historical reruns are not
recorded in daily backoff. While waiting in backoff, the primary run slot stays free so the fast
path, the History Lane, and `memory.entries` are not starved while weekly passes continue waiting
for yesterday's daily pass, and `enkeep_rerun_status` surfaces active backoff windows and recent
non-zero read-refused skip counts.

## History lane configuration (`history_lane`)

The History Lane is the unattended channel for digesting older KB chats (for example
imported message histories from chat sources) in low-peak windows, with its own queue,
watermarks, sub-rate limits and historical-era lifecycle. The landed layers are **H0**
(the `history_lane` configuration block), **H1** (a byte-offset Done index and the
`history/` sidecar storage primitives), **H2** (the discovery, day-fingerprint location
and typed de-duplication queue layer) and **H3/W3** (the WP-1.3 contract executor, the
four-level event-priority scan, I-8 era isolation, the production schedule mounting, the
independent model chain/limiter and the ops CLI). The lane stays dark by default:
`enabled` defaults to `false` and `mode` defaults to `shadow`; with it off the tick
hook is a zero-cost no-op, no `history/` directory is opened by the scheduler and
existing behaviour is unchanged. When enabled, scheduled rounds run a throttled
discovery reconciliation followed by one executor round inside the configured
low-peak windows, yielding to the daily/weekly/backfill passes and to
`pause_background`, stopping at the configurable live-resident-memory line
(`memory_yield_mib`, default 240 MiB). Since 0.7.6 the guard samples Linux
`VmRSS` (the current resident set, which falls back after a heavy pass) rather
than the lifetime `VmHWM` peak that only rises and could latch the lane shut
for the whole process lifetime after one large daily run; when the live sample
is over the line it runs one 30-second-throttled `runtime.GC` +
`debug.FreeOSMemory` reclamation and re-samples once, yielding only if the
post-reclaim RSS is still over the threshold; rounds also stop at the per-night
call budget. `shadow` extracts, archives raw answers and writes extract-done markers but
never writes memory state or Acks the queue; `pilot`/`active` commit `era=history`
entries through the locked store path and Ack processed units.

The H2 discovery layer (`internal/history`, entry point `RunDiscover`) runs a zero-model
reconciliation round: durable `kb.changed` chats message hints are appended to
`history/dirty.jsonl` only while the lane is enabled and the event source passes
`source_allowed` (a source-less event is recorded and filtered again from KB metadata); one
paged `kb.list kind=chats` pass plans candidates from the merged dirty set, per-chat
watermark changes and a stable FNV hash bucket covering one seventh of chats per night; at
most 400 `kb.get` meta reads are spent per round (overflow defers to the next round), and
each candidate chat walks `kb.day` `prev` links from its last-at day, fingerprinting every
day by line count plus a SHA-256 of normalized line text in `history/dayfp/YYYY-MM.jsonl`
as `unchanged` / `new_day` / `appended`. First boot treats days already covered by a
completed daily `Done` record as fingerprint-only bootstrap (no queue item); uncovered days
are stamped `era=history` when before `history_horizon` (otherwise `current`) and enqueued to
the typed `history/queue.jsonl` envelope with idempotent `(chat, day, fingerprint)`
de-duplication, newest-day-first stable `DequeueBatch`, durable `Ack`/`Skip` events and
atomic compaction. When a newer fingerprint for an already-pending `(chat, day)` is found
(a message appended after the first scan), the older pending item is closed with a durable
`skipped` event of reason `superseded` before the new fingerprint is enqueued, so each
`(chat, day)` has at most one latest pending item and the Shadow queue count aligns 1:1
with the newest discovered day content.

Source filtering is applied twice so the 400-`kb.get` round cap cannot be starved by
hundreds of out-of-scope chats: the list-projected `source` is filtered during planning
(zero RPC), and the authoritative `meta.source` is checked after `kb.get`. Out-of-scope
chats receive a lightweight watermark marker (`source` + `checked_at`, `scanned=false`)
that avoids re-spending `kb.get` on later rounds; opening the source allow-list later makes
those markers re-enter planning.

The round stops gracefully at the `max_bytes_per_night` / `max_days_per_night` budgets. A
truncated chat persists a resume checkpoint in `watermark.json` (`resume_day` plus the
`scan_messages` / `scan_last_at` snapshot) without advancing `messages` / `last_at`; the
next round continues the `prev` chain from the next unread day, so even a chat with more
than 60 days of messages converges over fixed-budget rounds (the regression test runs
2+2+1 day scans with `max_days_per_night=2`). The resume checkpoint is honored
unconditionally so an active long chat finishes its older chain instead of restarting at
the newest window every night; if the newest meta moved while that old chain was being
resumed, the completed old snapshot is watermarked as `scanned` and the new top segment is
picked up on the next round (the dirty hint stays unconsumed until then). A chat watermark
advances to `scanned=true` against the current meta only after its whole chain is scanned
and its fingerprints and queue items are durable, so a budget truncation or crash never
skips older days.
`DiscoverReport` exposes every counter (scanned chats, dirty hits, source skips,
new/appended/bootstrap/superseded/enqueued days, bytes read, truncation, repaired dayfp
logs and pending queue depth), which is what the `shadow=true` observation run reconciles
against the KB day files.

The settings form exposes one nested `history_lane` object (also accepted as the raw
`history_lane` JSON configuration):

| Key | Default | Meaning and validation |
| --- | --- | --- |
| `enabled` | `false` | Master switch for the dirty-hint recording, discovery and the scheduled executor. Default off: upgrading changes nothing. |
| `mode` | `shadow` | Executor mode: `off` (no execution), `shadow` (extract + archive + done markers only; no state writes, no Ack), `pilot` (commit pilot scope and Ack), `active` (full queue under the per-run budget and gates). Unknown values normalize to `shadow`; invalid strings are refused at config parse. |
| `shadow` | `true` | Legacy H0/H2 observation flag carried in discovery reports; execution mode is governed by `mode`. |
| `sources` | `[]` | KB chats source ids the lane covers (for example `lark`, `openwechat`); empty or `["*"]` covers every chats source. Matching is case-insensitive; duplicates are de-duplicated. There is no separate chat-group allow list: group participation is decided upstream by the KB selection/archive configuration. |
| `history_horizon` | `""` | Epoch boundary day `YYYY-MM-DD`; evidence dated strictly before it is historical era, and the boundary day itself is the first day of the current real-time period. Empty means no boundary. The extension ships no personal date; each deployment sets its own real-time-data start. Malformed dates are refused at config parse. |
| `windows` | `["00:30-02:45", "13:00-17:00"]` | Local low-peak windows as `HH:MM-HH:MM` with end after start (same-day ranges; at most 8). The lane starts only inside a window. An explicit empty list means no automatic window; malformed windows are refused. |
| `model` | `""` | Dedicated History Lane model id sent as the call's single `models` candidate, overriding the main route's Sonnet/Haiku chain for lane calls only; the online daily route is untouched. Empty inherits the main route. Accepted charset is letters/digits and `._:/+-`, at most 200 chars; no deployment-specific model id is shipped. |
| `effort` | `low` | Reasoning-effort hint (`""`, `low`, `medium`, `high`) for the lane chain; the validated backfill parameter is `low`. The current `model.complete` wire has no per-call effort field, so the value is carried on the extension request and validated until the wire supports it. |
| `max_tokens` | `16384` | Per-call output ceiling for the WP-1.3 contract. The form accepts `4096..32768`; normalization raises positive values below `8192` to the contract safety floor and caps at `32768`; `0`/missing takes `16384`. Values outside `4096..32768` are refused at parse. |
| `max_concurrency` | `2` | Lane private-limiter concurrency; clamped to `1..8`. The lane mounts its own `model.Limiter` (never the process-wide shared 4/20 limiter), so the validated ramp `2 → 3 → 4` and headroom to `8` need no code change. |
| `max_rpm` | `8` | Lane private-limiter calls-per-minute; clamped to `1..60`. Staged ramp `8 → 12 → 20`; the conservative default stays `8`. |
| `memory_yield_mib` | `240` | Live resident-memory yield line in MiB. The guard reads Linux `VmRSS` (current RSS, which falls after a heavy pass) instead of the lifetime `VmHWM`; an over-line reading triggers one throttled (30 s cooldown, shared across rounds) `runtime.GC` + `debug.FreeOSMemory` and a single confirming re-sample, and the round yields only if RSS stays over the line. `0`/missing normalizes to the locked default `240`; explicit values must be `128..1024` or `ParseConfig` rejects them. The effective value is in the `history-status` config summary, the round-done log (`mem_yield_mib`) and the lane config signature. |
| `max_calls_per_night` | `800` | Per-night model-call budget enforced by the scheduler across rounds; `0` = unlimited; clamped to `0..10000`. |
| `max_bytes_per_night` | `31457280` (30 MiB) | Per-night KB text read budget used by discovery; `0` = unlimited; clamped to `0..1 GiB`. |
| `max_days_per_night` | `60` | Per-night `(chat, day)` discovery budget; `0` = unlimited; clamped to `0..1000`. |
| `pilot_months` | `[]` | `mode=pilot` scope: only these strict `YYYY-MM` months are processed (max 24, trimmed/deduped). At least one of `pilot_months`/`pilot_chats` is required for an enabled pilot; an empty scope is refused by config validation and again at run time so the engine's empty-allow-list "admit all" path can never commit the whole backlog. |
| `pilot_chats` | `[]` | `mode=pilot` scope: only these exact KB chat ids are processed (each ≤128 chars, max 64, trimmed/deduped). The `history-status` summary reports only `pilot_chats_count`, never the ids. |

Numeric out-of-range values are clamped to the safe bounds above; malformed dates, windows,
mode/effort enums, model ids and out-of-range `max_tokens` / `memory_yield_mib` (non-zero
values outside `128..1024`) make `ParseConfig` reject the configuration (the hub shows the
error instead of starting the lane with a wrong schedule or a disabled memory guard).
The H1 Done index keeps the existing `done-index.jsonl` format and builds a key-to-byte-offset
index automatically on first use, so no migration is needed; the `history/` directory holds
the lane sidecars (`dirty.jsonl`, typed `queue.jsonl`, `watermark.json`, monthly `dayfp/`
fingerprints, `extract-done.jsonl`, monthly raw archives and cold digest-key logs) and never
grows `state.json`.

Three controlled CLI subcommands support stage-0 shadow/pilot acceptance and rollback inside
the data directory (structured JSON on stdout; run `history-purge` with the extension stopped):

- `enkeep-memory history-status -state <data dir> [-config <config.json>]` — queue
  pending/acked/skipped counts, extract-done count, monthly raw-archive statistics and the
  effective config summary (no rule text or answers).
- `enkeep-memory history-purge -state <data dir> [-dry-run]` — removes entries whose every
  evidence row is `era=history` (the pilot/active write shape) via `PurgeHistoryEra`; mixed-era
  and live entries are kept and counted; raw monthly archives and extract-done markers are
  preserved.
- `enkeep-memory history-replay -state <data dir> -month YYYY-MM [-dry-run] [-as-of YYYY-MM-DD]`
  — zero-model re-projection and re-settlement of one archived month for rule-change
  verification; it never writes state.

The core15 resident nucleus also gained a generic hard-rule floor: active hard rules
(`status="hard"` ledger rules including violation-promoted extracted rules with recent
14-day violations or cumulative count ≥ 3, and `[硬]`-marked active rules) receive
deterministic reserved seats ordered by violation frequency, no-object-anchor and stable ID,
so a single `[界]` boundary layer cannot monopolize the 15 seats / 1600 B segment; the
`≤15` count, `≤1600 B` rule segment, `≤8192 B` outer cap and cross-carrier dedup invariants
are unchanged.

## Applicability merge switch and shadow telemetry

Since 0.7.10, `applicability_merge` (`ENKEEP_APPLICABILITY_MERGE`, default `off`, manifest enum `off` | `shadow`) enables read-only shadow comparison of applicability-preserving merge, settlement, overview gate, ledger compact, and portrait guardrail rules while keeping effective behavior and persisted state/events byte-identical to `off`. Setting `"on"` in configuration or `ENKEEP_APPLICABILITY_MERGE=on` is intentionally folded to `shadow` with a warning counter across `curate`, `ledger`, `overview`, and `portrait` (switching `shadow -> on` via `UpdateConfig` is a no-op that preserves caches); enabling `on` waits for follow-up per-reading storage and unified exit rendering packages.

Under `shadow`, each package appends sanitized snapshots (`0o600`) to its own sidecar in the state directory without cross-package read-modify-write: `applicability-merge-shadow-curate.jsonl` (at most 64 `merge_diff` detail lines per `run_id` across all mid-run flushes for differing decisions, plus one `run_summary` line per flush tagged with 1-based `flush_seq` within `run_id`, `shadow_decision_panic`, and per-flush bounded signature histograms freed on flush; readers aggregating multi-flush runs sum additive counters across flushes with the same `run_id`, while `same_text_group_sig_upper_bound` / `same_text_group_sig_upper_bound_hist` apply within a single flush only), `applicability-merge-shadow-ledger.jsonl`, `applicability-merge-shadow-overview.jsonl`, and `applicability-merge-shadow-portrait.jsonl`. Rollback to `off` requires only flipping the switch back and retains existing sidecar files untouched.

## Development

See the extension's [README](../../extensions/enkeep-memory/README.md) for the offline replay and acceptance tools.

## Neutral prompt examples

Since 0.7.11, the daily and memory prompts are `daily/22` and `memory/3`: only their example sentences changed, to neutral wording, together with the examples in the tier-2 disambiguation prompt. A day counts as rerun once per prompt version, so days in the rerun plan (the `rerun_range` setting plus days queued with `enkeep_rerun`) are read once more with `daily/22`; with an empty `rerun_range` and nothing queued, no extra days are read.

## Refusal fallback, live route reload, and forced-rerun backfill

Since 0.7.12, `model_fallback` (empty by default, up to 8 model IDs) appends ordered fallback candidates after `model_long`/`model_short` on every step using the extension's candidate chain, without shipping deployment-specific model IDs; when empty, wire candidate lists are unchanged. Multi-candidate chains also continue through remaining candidates when an upstream returns `stop_reason: "refusal"`, and mixed chains containing only refusals and `not_offered` classify as `ErrRefused`. Route settings (`model_route`, `model_primary`, `model_long`, `model_short`, `model_fallback`, `model_long_above`, `model_timeout`) take effect on the next call via `UpdateConfig` without restarting the extension, including the History Lane when `history_lane.model` is empty; in-flight attempts finish on the route they captured.

The `signals_correct` step shares the deterministic binary-split refusal recovery with `daily`: refused batches split down to single candidates without rephrasing or bypassing single-item refusals, persist content-free retry metadata in `signals.json` keyed solely by `(session, seq, at)` (90-day / 500-entry retention, cleared once judged), and surface counts and refusal records on the run report. Per-day per-step `refusals`, `refused_fallbacks`, and forced-rerun `missing_raw` re-send counts are persisted in `model-routes.json` (omitted when zero).

For days explicitly queued with `enkeep_rerun` (`force: true`), Stage 2 replays intact stored answers across prompt versions along the shared binary-split tree (preferring current-prompt coverage before older prompts newest-first, preserving original prompt provenance, and not stamping the day as read under the new prompt when prior-prompt answers were replayed), calling the model only for never-answered leaves or chunks whose raw answer file is missing on disk. Normal daily passes, non-forced reruns, and `rerun_range` keep their existing behavior.

## Concurrent config reads

Since 0.7.13, configuration reads across the app and `internal/curate` serialize against `UpdateConfig` hot-reloads through a single leaf-locked snapshot accessor (`Curator.Config` / `Curator.UpdateConfig`), eliminating data races without changing configuration semantics or external behavior.

## Per-group claims persistence and rollback recovery

Since 0.7.14, curation passes record per-sighting applicability claims (`Entry.Claims`) alongside existing entry fields during observation, merge, seed sync, proposal confirmation, and live-delta drain, while keeping all exit, recall, and retirement readers unchanged. Authoritative day re-reads forget and replace `(unit, day)` claim slices with rollback protection for partial model refusals and mid-unit model interruptions; source forgetting and `history-purge` remove matching claim units without lowering standalone `Entry.Count`, and quiescent commit cleanup clears transient epoch watermarks in a second hot-only save phase so concurrent fast-path passes never block behind cold-tier re-tiering. If a state directory is temporarily rolled back to an older binary that strips `claims`, startup detects `claims-written.marker` and reconstructs hot-entry claims from the event log with conservative legacy fallback when older archives have rotated. Offline heap footprint can be inspected on a copied state directory via `enkeep-memory memprof -state-dir <dir> -mode claims`.

## Unified exit-line formatting

Since 0.7.15, `enkeep-memory` includes a shared exit-line formatter (`internal/exitline`) gated behind an internal switch (`UnifiedLine`, default off, keeping existing default output byte-for-byte unchanged). When enabled, upstream carriers (`internal/ledger`, `internal/overview`, `internal/portrait`) pass raw structured fields so only the final exit layer formats each line once, same-body merging stays scoped to the same routing lane using a shared identity comparator, citation tails appear only for unstated place reach and never truncate body or exception clauses under byte budgets, and all drop/hide reasons map to canonical `entry.ExitReason*` values with bilingual labels. Prompt versions, ruleset versions, and the public manifest settings schema are unchanged.

## Exit audit

Since 0.7.16, `enkeep-memory exit-audit -state <state dir|state.json> -resident-bytes N [-list legacy|core15]` is a read-only command that audits what the exits carry against the applicability readings (where, who, when) and the user's past applicability corrections. It reads every line through the merged pure readings in `internal/settle`, counts dangling references, expired lines and dropped conditions, measures the per-turn set against its room, and replays the user-grade corrections still in force to check for regressions, with no model call. It writes nothing and changes no exit output; it exits non-zero when a hard check is not at zero. `exit-audit` and `exit-gate` assemble the per-turn extras through one shared offline function, and line-formatting counts passed with `-line-stats` use the shared formatter's own `AuditStats` fields. Prompt versions, ruleset versions, and the public manifest settings schema are unchanged.

## Wire applicability on `memory.entries`

Since 0.7.17, `enkeep-memory` supports attaching folded applicability triples (`where`, `who`, `when`) to `memory.entries` items behind the `wire_applicability` setting (default `false`, overridable via `ENKEEP_WIRE_APPLICABILITY=1|0`, hot-reloaded on `UpdateConfig`). Blocks are emitted only when all three gates hold: the setting is enabled, the hub advertises the `memory_applicability` handshake capability (with `where.reincluded` gated on `memory_applicability_reincluded`), and `exitline.ReadingFromEntriesResolved` supplies per-entry corrections (`PerEntryCorrections=true`); otherwise `memory.entries` remains byte-for-byte identical to earlier releases. Until per-entry correction wiring lands in `exitline.ReadingFromEntriesResolved`, online emission remains inert by default.

Folding delegates to `settle.FoldForWire` via `exitline.ReadingFromEntriesResolved` and `FoldResolvedReadingForWire`, caches folded pool state once per snapshot on both the standard and Wave-2 (`pageWithW2`) read paths (avoiding extra per-dimension portrait backing allocations while the switch is off), converts exclusive valid-time end dates to inclusive hub end dates (`-1 day`) at the wire boundary, and routes all `where` bounds/mapping failures and dropped non-expressible exclusions (`exclusion_not_expressible` and user-grade `actor_exclusion_not_expressible`) through one disposal function (`resolveWireWhereIssue`). Entries are omitted whole (recording counts, reason codes, and entry IDs only — never entry text) on fold `NoSend`, any fold self-check violation, dropped non-expressible place or user-grade actor exclusions, end-date underflow or invalid calendar end date, or any `where` validation/mapping failure while carrying active exclusions; entries without active or dropped exclusions degrade only failing dimensions to explicit `{"mode":"unstated"}`. Snapshot-scoped per-pool audit counts are stored with monotonic snapshot sequence numbers (preventing oscillation between pools or stale snapshot overwrites) and surfaced in `enkeep_rerun_status` when `wire_applicability` is enabled.

**Operational prerequisite and `exit-audit` vs `exit-gate`:** Before turning on `wire_applicability`, run `enkeep-memory exit-audit` with the target hub's capability flags (the default `-wire-hub-caps memory_applicability,memory_applicability_reincluded`) and confirm it exits 0 (all hard checks pass, including `wire_fold_violation` and `wire_not_evaluated`). `exit-audit` exits 0 **only** when wire-boundary evaluation actually ran and passed: both `-wire-hub-caps none` (`wire_assumptions.status="skipped"`) and wire-boundary evaluation errors (`wire_assumptions.status="error"`) fail the `wire_not_evaluated` hard check and exit non-zero through the same failure path (`ErrExitAuditFailed`), distinguished in JSON by `wire_assumptions.status` and `reason`, so exit-code-only checks never mistake a skipped or errored wire check for a pass. `exit-gate` covers the Wave-2 self-card/atlas surface only and does not run applicability or wire-boundary checks. Regardless of the `wire_applicability` switch, `exit-audit` unconditionally runs wire-boundary evaluation through the shared `memsrc.HubPageWith` path under `-wire-hub-caps`, reporting `wire_assumptions` and `wire_applicability` and failing `wire_fold_violation` solely when fold self-check `Violations` are non-zero (legal `NoSendReason` omissions such as `user_exclusions_over_32` are counted with omitted entry IDs without failing `wire_fold_violation`).

**Known limitations:** Project and task place IDs still carry extension-internal naming until follow-up node-ID alignment lands, so `wire_applicability` and hub applicability matching should not both be turned on in production before that alignment completes. Omitting any `where` failure with active exclusions and any dropped `exclusion_not_expressible` / `actor_exclusion_not_expressible` is the conservative guard until per-node grade metadata is wired in the follow-up package; unifying offline `exit-audit` and production reader/context inputs (`KnownProjects`, `MainSpaceNames`, `TodoClosed`) is tracked in the follow-up wiring work. Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.

## Refusal classification across fallback chains

Since 0.7.18, candidate-chain error classification in `internal/model` follows a single ordered rule whenever no candidate answers:

1. Context cancellation, transport failures, and hub-level unavailability (`assistant_offline`, `permission_denied`, `unknown_method`, `unsupported`) still surface directly as cancellation/transport errors or `ErrUnavailable`.
2. Any candidate held by the hub (`model_paused`), in any order including across passthrough `stop_reason: "refusal"` continuations, still returns `*model.PausedError` so `Hub.Complete` waits out the hold and retries the whole chain before giving up.
3. Single-candidate `invalid_output` replies are handed to callers only when no candidate in the chain refused; if an earlier candidate refused, a trailing `invalid_output` stays a `format` failure and participates in refusal classification.
4. Chains where every candidate was `not_offered`, or where every candidate was `format`/`not_offered` with no refusal, still fall back to the legacy purpose-model call.
5. For any remaining unanswered chain where at least one candidate refused—regardless of candidate order or whether other candidates failed with `format`, `error`, `empty`, `timeout`, `not_offered`, or other candidate-level error codes—the route returns `*model.RefusalError` (`ErrRefused`, not `ErrUnavailable`) carrying a content-free multi-candidate summary (`"<model>: <reason>; ..."`, model IDs and failure codes only), allowing callers that support refusal splitting (`daily`, `signals_correct`, `consolidate`, `cards`) to split and retry the full chain and callers that skip refused batches (`triage`, `merge`, `abstract`, `review`, `ledger_map`, `overview`) to continue without stalling the run. Cached skip signatures (`MergeGroupSigs`, `MappedSig`, `ContractsSig`) are not advanced when any covered batch is skipped on refusal, and `ledger.Map` persists its refused batch count (`MappedRefused`) for display on the health and ledger pages so skipped batches retry on the next weekly pass. When a primary candidate declines during a fallback outage, the unanswered slice is recorded and skipped rather than re-read automatically, and can be recovered via a forced rerun (`enkeep_rerun` with `force: true`) of those days. Single-candidate empty-fallback wire lists and error messages remain byte-for-byte unchanged. Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.

## Bounded-window streaming daily prefetch

Since 0.7.19, concurrent daily curation (`Workers > 1`) streams digest requests on demand through a single bounded-window implementation (`prefetchWindow`, worker pool `W = min(Workers, model.LimitConcurrent)`, default result window `K = 3*W`, `12` at `W=4`) instead of building and holding the entire day's requests and replies in memory up front. At every point in Stage 2, live `model.Request` objects remain bounded to `<= W + 1` and completed unconsumed `model.Response` objects remain bounded to `<= K`, independent of the day's total unit count.

Before Stage 2 starts, the main goroutine snapshots configuration, language, graph registry types and predicates, per-unit provenance, recording lexicon, and the pre-Stage-2 ledger digest (shared across `Workers == 1` and `Workers > 1`), and builds requests through one shared pure builder so background goroutines never read mutable state, never log unsynchronized output, and never write token usage directly (limiting background store access to `DoneHas`, which reads in-memory state under `doneMu.RLock` and serializes any sidecar index build or torn-tail repair under the write lock). Per-part `Advance(seq)` evicts unconsumed older slots when refusal binary splits, rewrites, or live registry updates bypass the window, and `Close()` cancels and joins all background goroutines cleanly on early aborts (model unavailability, errors, background pause, or context cancellation) so lookahead calls stay bounded by the window while all completed calls remain accurately accounted, appending the three integer peak watermarks (`max_live_reqs`, `max_buffered_resps`, `max_in_flight`) to the `prefetched ...` summary log line. On-disk artifacts remain equivalent to `Workers = 1` (`done-index.jsonl`, `events.jsonl`, and `raw/*` raw byte-for-byte identical; `state.json` identical in raw byte length and canonical key-order JSON), and `requestKey`, global rate limiting, refusal binary splitting, prompt versions, ruleset versions, and the root marketplace catalog are unchanged.

## Per-group applicability reading (`claims_read`)

Since 0.7.20, `enkeep-memory` wires per-group applicability reading (`Entry.Claims`) and two-grade applicability corrections (`applicability-corrections.jsonl`) behind the transitional `claims_read` setting (`off` | `shadow` | `on`, default `off`, overridable via `ENKEEP_CLAIMS_READ=off|shadow|on`, hot-reloaded on `UpdateConfig` with normalized change detection and cache invalidation; unknown runtime values normalize to `off`). Under `off` and `shadow`, all session/hub/static-exit payloads (`memory.entries`, static export files, person portrait cards, KB person-page profiles, ledger, overview, portrait) and persisted state (including durable self-card freeze keys and `off` overview shadow snapshots) remain byte-for-byte identical to prior releases; `shadow` emits count- and ID-only comparison telemetry (never raw entry text) across `overview`, `curate`, and `exit-audit`. Offline diagnostic artifacts intentionally record their mode provenance (`claims_read` / `claims_read_source`) even under default `off`: `exits` prints `claims_read: <mode> (source: <source>)` on stdout, `review-bundle` writes `claims_read` and `claims_read_source` in `summary-v04.json`, and `exit-audit` / `exit-gate` include `claims_read` / `claims_read_source` in JSON plus a first-line stderr provenance note.

When `claims_read` is `on`, `exitline.ReadingFromEntriesResolved` is the single shared entry point across all exits (`memory.entries`, static files under `instructions.md` / `projects/<slug>.md` / `skills/*.md` / `inbox/context.md`, person portrait cards, KB person-page writeback, curator card/tip accessors, ledger, overview, portrait, `exit-audit`, `exit-gate`, and `applicability-import`) and internal lifecycle passes (retirement, slot settlement, self-card slot inputs, and overview promotion). The extension's own UI pages (`peopleTab`, `cardPage`) intentionally remain unfiltered under `claims_read=on` because the user is viewing their own data. `ReadingFromEntriesResolved` reads persisted `Entry.Claims`, contracts covered direct live leaf overlaps (`settle.ContractTopEntries`, preserving sub-containers and grandchildren) before expanding live class/abstract members up to two levels via `settle.BuildContractMembers` using canonical hot+cold lookup (`store.EntryLookup`) and trimmed entry-ID grouping (`settle.DefaultCorrectionGroupID`, preserving `-ap<N>` split-sibling identity), looks up per-entry two-grade corrections in `O(1)` from a pass-scoped `settle.ApplicabilityCorrectionIndex`, and sets `PerEntryCorrections=true` — activating `wire_applicability` emission on `memory.entries` whenever `wire_applicability` is also enabled and the hub advertises `memory_applicability`.

**Before enabling `claims_read`:**
- **Pair `claims_read=on` with `wire_applicability=true` when your hub supports `memory_applicability`:** Run `enkeep-memory exit-audit` with the target hub's capability flags first and confirm exit `0`; release sign-off recognizes only an audit run whose output reports `claims_read: "on"`. When `claims_read=on` runs while wire applicability cannot be delivered to the hub (`wire_applicability=false`, hub lacks `memory_applicability`, or a specific item cannot carry wire triples), context-unaware `memory.entries` items omit any entry carrying a user-grade partial exclusion (`where` or `who` user corrections; direct/`about_me`/`onboarding` unresolved to-do bounds; or differing user-grade `when` windows where at `now` at least one counting occasion is active and at least one is already inactive — differing windows that are all currently active emit normally) or a pure-seed limited place scope (`seed_limited_scope_where`), recording counts, reasons, and entry IDs (never text) in offline `exit-audit` and wire audit. When wire triples are delivered, every active partial-exclusion dimension (`where`, `who`, `when`) is verified individually so an entry is omitted whole if any user-grade dimension degrades at the hub boundary; differing per-place deadlines emit the widest `when` plus a canonical per-place deadlines condition clause in text (shortening only body text to stay within `MaxText`, never truncating the condition clause, and omitting user-grade overflows whole under `deadlines_clause_over_max_text`). Synthesized surfaces (`profile:*` summaries, `portrait:*` bio/claims, Wave-2 self-card slots, person portrait cards, KB person-page profiles, and curator card/tip accessors) always obey the unified `exitline.CheckSynthesisSources` filter under `claims_read=on` regardless of `wire_applicability`: user-authored items emit unless excluded themselves, traceable synthesized items omit if any backing entry fails synthesis eligibility, untraceable synthesized items (such as `profile.Summary.Recent`) are omitted under `synthesis_source_untraceable`, and offline `exit-audit` reports unified `synthesis_filtered_*` counts, reasons, and IDs. Context-aware exits (static export files per project, skill, instructions, and inbox context) judge each file's occasion directly. Entries with reading-grade-only restrictions continue to emit normally.
- **Expected `shadow` overhead:** Under `shadow`, live `memory.entries` reads and self-card surface reads perform zero extra disk reads or `stat` calls and produce outputs and durable freeze keys byte-for-byte identical to `off`. During background passes (`RunDaily`, `settle_v2`, and overview refresh/periodic runs), `shadow` loads `applicability-corrections.jsonl` once per pass into an in-memory per-entry index (`O(1)` lookup per entry) and executes an extra read-only `on`-mode comparison pass, recording count-/ID-only telemetry (`claims_read_settle_diff`, `settle_v2` mismatch counts via `totals.claims_vt_mismatch`, and overview shadow records tagged `source_switch: "claims_read"` separately from `applicability_merge`; under `off`, overview shadow records omit `source_switch` identically to prior releases). Per-entry legacy-vs-claims exit diffs (`ShownDiff`, `CiteDiff`, `FoldInexact`) are computed offline by `enkeep-memory exit-audit`, not during `RunDaily`.
- **Fail-closed correction log:** Both reader and writer enforce a 1 MiB per-line limit (`settle.MaxApplicabilityLogLineBytes`). If `applicability-corrections.jsonl` is unreadable or contains malformed, truncated, or oversized lines, persistent KB person-page writeback under `claims_read=on` skips proposals for that pass (`people_writeback_skipped_log_unreadable`) so unfiltered profiles are never written to the knowledge base (resuming automatically once the log is readable), while read-only exits and lifecycle passes (`memory.entries`, static export, person cards/tips, retirement, `settle_v2`, and overview) fall back fail-closed to `off` for that pass without applying a partial prefix, withhold wire triples, report sanitized issue counts and reason in `enkeep_rerun_status`, and fail the `log_unreadable` hard check in `exit-audit`.
- **Offline CLI mode selection and verification:** Offline commands do not persist or read a separate runtime config file under the state directory. `exit-audit`, `exit-gate`, `exits`, and `applicability-import` accept `-claims-read <off|shadow|on>`, which overrides `ENKEEP_CLAIMS_READ`; all offline commands — including `review-bundle` (`GenerateReviewBundle`) — fail non-zero on an unknown `-claims-read` or `ENKEEP_CLAIMS_READ` value without silent fallback (whereas the online runtime normalizes unknown values to `off`). When neither is supplied, the release gates (`exit-audit`, `exit-gate`) default to `on` (`source: "default"`, matching `-wire-hub-caps` target-state evaluation) while non-gate commands (`exits`, `applicability-import`, `review-bundle`) default to `off` (`source: "default"`). Every command records its effective `claims_read` and `claims_read_source` (`flag` | `env` | `default`) in its diagnostic output, and `exit-audit` / `exit-gate` also print `audited with claims_read=<mode> (source: <source>)` as the first line on stderr. Running `exit-audit` with `-claims-read off` or `shadow` audits exits under that premise without failing solely on mode, marks `claims_audit` explicitly as `status: "not_applicable"` with `reason: "claims_read=<mode>"` (still reporting informational old-vs-new shadow counts under `shadow`), and does not qualify for release sign-off; release sign-off recognizes only an audit run whose output reports `claims_read: "on"`. All numeric counter fields and ID slices on `claims_audit` (`ClaimsAuditReport`) use `omitempty`, so an omitted count key means `0` (and an omitted ID slice means empty). Verifying main-space exclusions against the main conversation via `enkeep-memory applicability-import` requires `-claims-read on` (or `ENKEEP_CLAIMS_READ=on`); under `off` or `shadow`, `applicability-import` preserves the legacy matcher unchanged.
- **Same-day self-card freeze:** Under `claims_read=on`, the daily durable self-card freeze tracks the normalized mode and correction-log version so newly added user exclusions or switching back to `off` take effect immediately the same day; under `off` and `shadow`, the freeze key is identical to prior releases so upgrading never triggers re-freezing.

**Known limitations:** `claims_read` is a transitional rollout switch intended to be removed once per-group reading is enabled and observed stable in production. `FoldForWire` omits entries carrying more than 32 user-grade exclusions via `NoSend` / `NoSendReason="user_exclusions_over_32"` (counted with entry IDs only, without triggering fold self-check violations), and `settle_v2` under `claims_read=on` closes slot validity at `today` on any `FoldForWire` `NoSend` (including `user_exclusions_over_32`). Under `claims_read=on`, `profile.Summary.Recent` is omitted until per-line source entry IDs are persisted, and direct/`about_me`/`onboarding` entries bounded by unresolved to-do deadlines remain omitted when wire applicability is unavailable (`TodoClosed` remains empty until to-do close-day wiring lands). Direct statements whose place scope is limited only by where they were spoken (without a user exclusion event) do not trigger whole-entry omission when wire is unavailable; only pure-seed limited place scopes (`seed_limited_scope_where`) and explicit user exclusion events do. Offline `exit-audit` still cannot observe hub-only live runtime state (`live_delta`, `rulebook_dedupe`, `shared_tombstones`, `worker_handoff`, `history_lane_projection`, live `memory.entries` snapshot paging filters such as `Pageable`/`idRe`/non-active withholding/`HubPoolMost`, self-card prefix replacement, or `overview_standing=single`). Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.

## Unreadable and truncated reply handling

Since 0.7.21, replies truncated at the output limit, empty, non-JSON, or carrying JSON objects whose field types fail unmarshaling are never marked `Done` with zero extractions:

1. **Single classification and shared binary split (`internal/model`)**: `fromInvalidOutput` hands a nonconforming `invalid_output` reply to callers only when the text is a complete, valid JSON object (such as missing or extra schema fields); empty, truncated, non-JSON, array, `null`, and markdown-fenced replies are rejected. Unanswered chains with no refusal and only `format`/`not_offered` failures classify as `*model.UnreadableOutputError` (`ErrUnreadableOutput`, distinct from `ErrRefused` and `ErrUnavailable`), skipping legacy fallback when single-candidate `fromInvalidOutput` fails or multi-candidate messages carry the hub's verbatim unreadable/truncation notices (`the reply has no JSON value` or `(the reply was cut off at max_tokens)`), while schema mismatches on valid JSON objects retain existing fallback behavior and mixed `format` + `timeout`/`error` chains remain transient errors. `model.SplitOn` fixes its classifier to `model.SplitCauseOf`, preserves existing split depths and batch sizes, and records split-tree call counts in `daily_split_calls` / `signals_correct_split_calls`.
2. **Unified records, separated reporting, and step alignment**: `store.Refusal` and `signals.RefusedCandidate` carry an optional `cause` (`omitempty`) field; refusal records omit `cause` and preserve existing refusal counters, whereas unreadable leaves record `cause: "unreadable"` (never writing `Done`), surface in separate daily-report and health-page sections, and increment `DayCost.Unreadable`. All steps route through `model.SplitCauseOf`: `consolidate` and `cards` leave single unreadable items pending without `flagStandalone` (counted under `consolidate_unreadable` / `consolidate_unreadable_pending` and `cards_unreadable` / `cards_unreadable_pending`, with a content-free notice line in daily and weekly reports), `ledger_map` reuses its halving and deterministic fallback path, `overview` weekly and monthly passes count skipped unreadable batches/facets separately (`*_unreadable`) and display a content-free notice in the weekly/monthly report (skipped periodic facets are not auto-retried; weekly passes re-cover them in the next rolling window, while monthly passes wait until the next month or a manual `enkeep_overview_run`), `history` marks unparseable replies `error` before archiving, `weekly` cluster merge runs `deterministicMerges` on JSON type mismatches, `Revalidate` skips stored unparseable raw files, and `seed_sensitive` still aborts import on any error.
3. **Forced-rerun recovery of historically unparseable chunks**: During forced reruns (`enkeep_rerun` with `force: true`), `buildForcedDayDone` streams zero-count daily raw files one at a time through the shared `parseDailyOutput` parser, feeding `unparsedRawKeys` and `staleKeys` into `dailyForcedPlanWithLang` (shared by bounded-window prefetch and sequential digestion) so only unparseable leaves are re-sent (`digest_unparsed_requeued`), intact siblings and valid empty replies replay with zero calls, post-batch cleanup clears only stale hot `answer/schema` rejections while preserving newly written rejections, forgotten sources remain absent via knowledge-base deletion and `ForgetSources` scrubbing, and normal daily runs perform zero extra raw-file scans. Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.

## Streaming cross-page work folding and signals-stage memory bounds

Since 0.7.22, paginated folded session reads and the daily signals stage reduce transient and retained heap overhead with zero changes to persisted artifacts, cursors, counts, or model requests:

1. **Cross-page streaming work folding (`internal/hubapi`)**: `FoldWork` and `HTTP.items` share a single `workFolder` state machine. When `q.Fold && q.Through == 0`, pages feed directly into the open `workFolder` across page boundaries without buffering raw tool payloads across pages, flushing at every return path (errors, page-cap truncation, empty pages, stalled cursors, and completion) while keeping raw-item pagination cursors, `thinking`-first headers, empty-`tool_input` `Text` fallback, and unfolded `From..Through` segment reads unchanged. `isEditWriteTool` avoids copying tool inputs on non-edit/write tools via an ASCII fast path with full Unicode `strings.ToLower` fallback for any byte `>= 0x80`.
2. **Incremental byte counting and bounded `dig` retention (`internal/signals`)**: `gather` (`FoldBytes`) and `ask` (`SegmentBytes`) compute exact `len(json.Marshal(items))` incrementally via `jsonItemsBytes` using a single reused encoder buffer instead of marshaling entire slices at once. `ask` records `shownCount` before every return path so `st.Sources["tools/segments"].Lines` stays unchanged, shrinks `got.shown` to only items referenced by mined entries, and releases `shown`/`entries` immediately after `keepMined`.
3. **Post-digest reference cleanup (`internal/curate`)**: `RunDaily` captures `nUnits := len(units)` and clears `units`, `byRef`, `admitted`, and `decisions` immediately after Stage 2 digestion so Stage 1 references are not kept live into consolidation and signals. Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.
