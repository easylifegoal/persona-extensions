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
the call phase and build elapsed times. The existing end-of-day line keeps the per-stage wall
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

Since 0.7.18, the wire boundary deterministically aligns `where` place coordinates against an immutable `WirePlaceIndex` built from KB projects (including `dirs`), `assistant.conversations` (`ConversationPlaces` with direction-leader `space=""`, leaving `Conversations` unchanged), and cached session places stored in a lightweight atomic sidecar (`wire-places-cache.json`, refreshed asynchronously on startup, `Publish`, and KB-only `kb.changed(projects)` when `wire_applicability` is active, serialized against cancel/close barriers so no disk write occurs after hot-reload off or shutdown returns, and loaded read-only by `exit-audit` only when hub wire capability is present with `places_cache_status` / filename-only `places_cache_reason`, omitted under `-wire-hub-caps none`; corrupt, incomplete, or expired sidecars are discarded wholesale). Emitted place IDs are never rewritten (trimming, case-folding, and whitespace collapsing remain the hub's responsibility; pre-check enforces the hub's 1..128-rune opaque `MemoryPlaceID` rule requiring at least one non-whitespace rune and no Unicode control characters, allowing leading/trailing whitespace verbatim). Both pre-check validation and alignment failures route exclusively through `resolveWireWhereIssue` with user-grade vs reading-grade separation (user-grade exclusions, reinclusions, and user×user collisions omit the entry whole with entry ID recorded; reading-grade failures widen cleanly with zero orphan `reincluded` nodes), and `WireApplicabilityAudit` / `exit-audit` report `aligned_exact`, `aligned_coarsened`, `aligned_degraded`, `aligned_no_send`, and `aligned_no_send_ids`.

**Known limitations:** Batch agent session-place resolution awaits the hub's session-places RPC (`WireSessionPlacesFetcher` defaults to unavailable; entries relying on unresolved agent session coordinates route conservatively through `resolveWireWhereIssue`). Unifying offline `exit-audit` and production reader/context inputs (`KnownProjects`, `MainSpaceNames`, `TodoClosed`) is tracked in the follow-up wiring work. Prompt versions, ruleset versions, and the root marketplace catalog are unchanged.
