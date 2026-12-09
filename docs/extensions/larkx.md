# Feishu through LarkAgentX (larkx)

[Documentation](../README.md) · [Source](../../extensions/larkx/)

This extension (id `larkx`) reaches Feishu as the user, next to the hub's own `lark-cli` integration (nwverse/persona#1487). It runs [LarkAgentX](https://github.com/cv-cat/LarkAgentX), a Python library for the Feishu web client, as a connector program: the user signs in with a QR code, every message arrives over the web client's long connection, the assistant can send as the user after a confirmation on the phone, and a trigger prefix (`/agent` by default, configurable via `agent_prefix`) or a self-mention in any chat hands a request to the assistant. It is an ordinary connector and channel program (Persona's `docs/connector-protocol.md` and `docs/extensions/channels.md`), so the hub needs no change.

This page describes version 0.4.22. When the manifest shown in the install preview disagrees with this page, the manifest wins.

| Extension point | Contribution | Behavior |
| --- | --- | --- |
| `connectors` | `larkx` (飞书（LarkAgentX）) | Capabilities `status`, `tools`, `actions`, `events`, `inbox`, `archive`, `login`, `threads`, `outbound_send`, `fallback`. Inbox kinds `dm`, `mention`, `group`. `larkx_*` actions are `confirm_always`. |
| `assistant` | `larkx` | Instructions in `assistant/instructions.md`: when to use `larkx_*` and when `lark-cli`. |
| `channel` | `larkx` (飞书 /agent) | Kind `im`, on the `larkx` connector, with `threads` and `push`: the user's own messages starting with the configured `agent_prefix` (`/agent` by default) or mentioning themself reach the assistant, and answers are posted as the user. Each group topic or direct-chat request chain has a conversation of its own when `agent_group_topics` is enabled (default); turning it off sends both group and direct-chat requests to the channel's target. Pushes go only to the user's chat with themself. Markdown (`format: "markdown"`) and plain text, at most 4,000 characters. |

## Before you use it

- **Unofficial protocol.** LarkAgentX reverse-engineers the Feishu web client's undocumented protocol. It can stop working whenever Feishu changes it, it may not fit Feishu's terms of use, and the account may be flagged by Feishu's risk controls. Whether to use it is the account owner's decision; for a company account, check the company's rules first.
- **The sign-in is a full web session.** Whoever holds it can read and write Feishu as the user. It is stored through `connector.secrets.*`, encrypted with the hub's key, and never written to a file or the log. To revoke it, sign out in the connector settings or remove the device under Feishu's signed-in devices. Signing out cancels startup restoration and its retries; an in-flight backend request finishes before sign-out returns, and cannot reactivate the old account. Starting a new QR sign-in also cancels restoration of the saved session.
- **It runs as the hub's system user.** LarkAgentX's code can read and write the files that user can; where the hub enforces it, its network is limited to the manifest's `permissions.network`. LarkAgentX is pinned to one commit and checked file by file, so an upstream change reaches the hub only through a new release of this extension.
- **Messages are stored in plain text** in the extension's data directory (`larkx.db`, mode 0600) and deleted when the extension is uninstalled. Local retention is controlled by **本地消息保留天数** (`message_retention_days`, 1–365 days, default `30`) and runs daily (plus once after startup) on the connector's existing announcement loop independently of knowledge-base archiving: when archiving is disabled (or idle past 5 minutes), all local messages older than `message_retention_days` are pruned and reclaimed on disk (`PRAGMA secure_delete = ON` + `VACUUM`); while archiving is active, unarchived rows wait for the hub's archive cursor before deletion. Deleting local cache rows does not affect sending, and `thread.page` still fetches older history from Feishu on demand.

## LarkAgentX and its license

LarkAgentX has no license. Neither this repository nor the extension's package carries its code: the package holds only this extension's own program. On first start the program downloads LarkAgentX from GitHub (`codeload.github.com`) at the commit pinned in `src/larkx_persona/upstream.json`, keeps only the files listed there, and checks each one's SHA-256; a missing or different file fails the start and nothing is kept. The copy lives in the extension's data directory (`larkagentx-<commit>/`); a new pinned commit replaces it.

Its dependencies are installed the same way, with `pip install --require-hashes` from PyPI into the data directory (`deps-py3X-<hash>/`). `requirements.txt` pins every package, the transitive ones too, with the SHA-256 of each of its files on PyPI. Directories left by earlier Python versions or requirement files are removed.

## Two ways to reach Feishu

| | `lark-cli` (hub integration) | LarkAgentX (`larkx`) |
| --- | --- | --- |
| Interface | The official open platform | The reverse-engineered web protocol |
| Identity | An app, with the user's authorization | The user |
| Setup | Install and authorize `lark-cli` on the hub's machine | Install the extension, scan |
| Every message, live | No (IM events go to bots only) | Yes (long connection) |
| Sends as | A bot | The user, after a phone confirmation |
| Inbox and knowledge base | No | Yes |
| `/agent` in any chat | No | Yes |
| Docs, calendar, minutes | Yes | No (messages only) |

They can be installed together and know nothing of each other. `larkx` does not take over the hub's `lark` connector.

## Install and sign in

The machine the hub runs on needs Python 3.9 or newer with pip. Install the extension from this market (see [installation](../installation.md)), then:

1. On first start the program downloads LarkAgentX and installs its dependencies, which takes a minute or two. Meanwhile the connector reports the `starting` state with 正在准备运行环境 ("preparing the runtime"). Older Persona hubs that do not recognize `starting` can still display the preparation message as an error, as before. If initialization fails, it reports `error` saying why and asks for Python 3.9+, pip, and access to PyPI (`pypi.org`, `files.pythonhosted.org`) and GitHub (`codeload.github.com`).
2. Open 飞书（LarkAgentX） in the connector settings and scan the QR code with the Feishu app. A code expires after about a minute and is replaced.
3. Optionally set 站点 (site: Feishu or Lark; changing it needs a new scan) and 分拣规则 (your own triage rules, used instead of the hub's global ones).

## What it does

| Capability | How |
| --- | --- |
| Sign-in | `login.step` with `kind: "qr"`; the code comes from LarkAgentX's `QrLogin` and is replaced when it expires. |
| Receiving | LarkAgentX's long connection, reconnecting with a 1–60 s backoff. After a reconnect it catches up on the 30 chats that moved last, up to 50 messages each. |
| Inbox | One item per known group topic. Direct chats and group messages without a known topic keep their chat-level thread. A reply from the user settles only that thread. Direct messages and @-mentions go to model triage. For other group messages, the reminder state determines whether to triage, omit, or fold the item. Each item the user has not answered yet also carries `last_text`, the newest message's full text up to 4,000 characters (left out when that message has no text), which the hub matches watch-rule keywords against; `preview` stays the first 200 characters, for display. Older hubs ignore `last_text`. |
| Thread page | `thread.page` serves what the program has kept and reads older messages from the server by position. Topic pages show locally retained messages from that topic. Pictures come through `thread.media`; files show their names only. |
| Knowledge base | `archive.changes`; the cursor is a local row number, so nothing is delivered twice. The identity hint is `lark`. |
| Assistant tools | `larkx_status`, `larkx_chats`, `larkx_messages`, `larkx_members`, `larkx_search`. |
| Sending | `larkx_send` (to a chat; `reply_to` answers in a message's topic) and `larkx_send_dm` (a direct message to a person). Both send plain text or Markdown (native Feishu `POST` `type=2` with `MARKDOWN`, tag `49`) plus optional local `image` and `file`; see [Markdown rich-text sending](#markdown-rich-text-sending) and [Pictures and files](#pictures-and-files). |
| `/agent` and self-mention | The user's own live message that starts with `/agent` (or the trigger prefix set in `agent_prefix`: must start with `/`, not `//`, be 2–32 characters with no whitespace, control characters or colons; blank or invalid values keep `/agent`), or contains a rich-text @ tag for that same signed-in account, goes to the hub with `channel.receive`, with the chat it was written in and the messages just before it. The self-mention is removed from the request; with no other text, the existing empty-request context behavior applies. Only a real @ tag counts, not an `@name` typed as plain text. The setting `agent_mention` is enabled by default; turning it off leaves the trigger prefix available. In both group and direct chats, the request carries its topic or reply-chain root as `thread` (see below; controlled by `agent_group_topics`, enabled by default). The answer comes back through `channel.send` and is posted as the user, ending with an AI-answer mark. Only a reply to one of the user's own requests, or a push (below), is sent (anything else is `cannot_send`), each once. Fetched history, old messages, other people's messages and the answers themselves never trigger it. For POST rich text, the title line does not block the trigger prefix, child elements keep their order, and up to four inline images (3 MB each) are forwarded as channel images. |

**What you did in Feishu, as evidence.** The connector reports what you did after a conversation's newest incoming messages as `owner_response`, and the hub decides what it means (nwverse/persona#21483). When you sent the newest message, the item is still reported `done: "replied"`, and `owner_response` carries your reply: `{"kind": "reply", "text", "at", "position", "on"}`, with `on` set only when your message replies to one. When the newest message is someone else's, the connector looks up your own reactions on the newest three unanswered incoming messages with `reactions.PullReactionsRequest` and reports the newest one it finds as `{"kind": "reaction", "reaction", "on", "position"}`. That report carries no `done`. Only reactions you have now count: other people's reactions and reactions you removed are never reported. Reads are kept in the store and read again after two minutes, at most 50 messages per poll in one request. Folded group noise is not looked up. A failed lookup counts as no reaction for that poll. A hub that does not know `owner_response` ignores it.

**Inbox group triage.** Add the group IDs returned by `larkx_chats` to `inbox_triage_chats` to see ordinary messages from those groups sorted by your Inbox rules, including in muted groups. Leave `triage_rules` blank to inherit the global rules. Ordinary group messages fall back to Noise when the triage model is unavailable. For a topic item, Inbox replies go to the topic root. Existing chat-level items still reply to the chat.

**Per-topic conversations (groups and direct chats).** The channel declares `threads`, and when **群聊与私聊各开对话** (`agent_group_topics`, enabled by default; key name kept for hub compatibility) is on, every request in a group or direct chat carries `thread`, `<chat>:<root or id>`: the topic or reply chain it was written in, or, for a top-level request outside a topic/chain, the request itself, since its answer replies under that message by default. In a topic group every topic counts the same way. Alongside `thread`, `channel.receive` also emits additive `chat_id`, `chat_kind` (`direct`, `group`, or `topic`), and `topic_id` (set for group topic/thread messages) for hubs that support structured routing; direct chats keep `chat_kind: "direct"` without `topic_id`, and older hubs ignore the additive fields and continue using `thread`. Under legacy routing (when `integrations_v2` is off) or when `integrations_v2` is on without an explicit `thread_mode`, the hub gives each `thread` a conversation of its own in both groups and direct chats: a top-level request starts a new assistant conversation, a follow-up in that topic or reply chain continues it, and `/new` there resets only that thread. When **Settings › Labs › `integrations_v2`** is enabled on the hub with an explicit `thread_mode`, the hub controls routing by mode: `channel_default` sends all requests to the channel's target regardless of `agent_group_topics`; `per_group_and_topic` merges non-topic group requests into one conversation per group and starts a separate conversation for topic follow-ups; `per_topic` isolates only group topic messages; and in both explicit split modes the hub currently still routes `chat_kind: "direct"` messages to the channel's default target regardless of `thread`. Turning `agent_group_topics` off (`false`) suppresses `thread` for both group and direct chats (and suppresses `topic_id` and group/topic `chat_kind` for groups), so all requests go to the channel target under both legacy and `integrations_v2` routing. A hub without per-thread conversations (nwverse/persona#11939) ignores `thread`, and every request goes to the target.

**Reply placement.** With **/agent 话题回复** (`agent_reply_in_thread`, enabled by default) on, answers to requests outside a topic open a thread in regular groups and direct chats (`isReplyInThread=True`). For a main-stream request that quotes another message, **/agent 引用回复落点** (`agent_quoted_reply_target`) determines the thread's root. `request` (the default) opens the thread under the user's own request. `quoted` uses the quoted message's root if available and falls back to the request. Both options apply to the configured trigger prefix (`/agent` by default) and self-mentions.

With `agent_reply_in_thread` off, answers to requests outside a topic quote the user's own request in the main chat stream for either target setting, even when the request quotes another message. For plain replies and replies with `@` mentions, LarkX sets `rootId` and `parentId` to the request ID and omits `isReplyInThread`. Existing topics keep their replies inside the topic, and topic groups always use native topic replies without `isReplyInThread`. Assistant conversation routing is independent of these settings and is controlled by `agent_group_topics` and channel `thread_mode`.

**Pushes.** The channel declares `push`, so the hub can send what comes after an answer: a background task's report, a main-chat turn started elsewhere, a reminder. It sends them only after the user turns on the channel's "Send notifications here too" (推送也发到这里) or "Sync main chat" (同步主对话) switch in the app; both are off by default. A push has no `reply_to` and may carry anything the assistant knows, so it goes only to the user's own chat with themself (the direct chat opened with their own id), as the user, ending with the AI-answer mark. Before the first push of a sign-in, the program checks that this chat is a direct chat whose member count is exactly 1 and whose owner is the user. The check fails closed: a missing or unreadable count or owner means no push. It never falls back to another chat: when the chat cannot be found or fails the check, the push is `cannot_send`. A send with `reply_to` still has to answer one of the user's own requests (#533).

**Command hooks.** Optional, and off until both **/命令 Hook** (`command_hooks`) and **Hook 地址** (`command_hook_url`) are set. See [Command hooks](#command-hooks): the user's own live message that starts with one of the listed commands goes, as a signed JSON POST, to the user's own address instead of the assistant.

**Writes.** `confirm_always: ["larkx_*"]`: even an `allow` in `connector_gate` is held for the phone confirmation, so the assistant cannot send as the user without them. The confirmation names the recipient, quotes the message a reply answers, lists every picture and file to be sent, and shows the full text. A direct chat seen only through the user's own messages says it does not know the other person yet. A reply the user sends from the app goes through `inbox.reply`, where pressing send is the confirmation.

Each send runs at most once per `request_id` (actions) or `client_id` (replies); an action without a `request_id` is refused. When the result is unknown (the request failed, or the answer has no message id), the program returns an error and never retries, because the message may have gone out.

**Scoped Agent communication.** Version 0.4.18 adds the hub-authorized `outbound_send` transport for existing conversation ids; 0.4.21 also resolves a numeric user id through the read-only P2P chat mapping and verifies the destination as a direct conversation. For that user-id branch, the signed-in account and exact recipient must be the only listed human members (or only the owner for a self-chat); incomplete or unexpected member lists refuse the send. See [transport behavior and limits](../../extensions/larkx/README.md#scoped-agent-communication-0421). The hub setting stays off until approved, and a scoped grant is still required. This transport is separate from the existing `confirm_always` tool path; it does not relax that gate.

**Nothing is marked read.** LarkAgentX's own `lark listen` marks handled messages read; this extension does not, so unread counts in Feishu stay as they are.

## Markdown rich-text sending

The channel advertises `capabilities.format: "markdown"`, and outbound paths (`larkx_send`, `larkx_send_dm`, `inbox.reply`, `/agent` replies, and pushes) format Markdown when syntax is present while leaving plain messages untouched:

- **Native `MARKDOWN` (`tag=49`) `POST` (`type=2`).** When `text` uses Markdown (headings, bold/italic/bold-italic, strikethrough, inline code, fenced code blocks, blockquotes, unordered/ordered lists, horizontal rules, GFM tables, or `[label](https://...)` links), `larkx` sends a Feishu `POST` (`type=2`, empty title) with a native `MARKDOWN` (`tag=49`, `MarkdownProperty`) element so headings, dark-mode-safe inline code, tables, and syntax-highlighted code blocks render natively on Feishu clients. Plain text without Markdown syntax and bare HTTP(S) URLs stay on the original single-`TEXT` (`type=4`) fast path; `snake_case` identifiers do not trigger underscore bold or italic parsing.
- **Mixing `@mentions` with Markdown.** When explicit `mentions` accompany Markdown, lines outside fenced code blocks, code spans, and URLs that reference `@name` (including mention-bearing headings, blockquotes, lists, and table rows) are emitted as `P` (`tag=3`) paragraphs carrying `AT` (`tag=5`) elements, `atIds`, `anchorIds`, `atUserIdList`, and inline styles, while the surrounding Markdown sections remain native `MARKDOWN` (`tag=49`) blocks. Supplying `mentions` whose `@name` only appears inside plain unmentioned text or code blocks still raises `ValueError`.
- **Rejection fallback and at-most-once guarantees.** Only when Feishu explicitly rejects the `POST` payload (HTTP `4xx`, non-zero `Packet.status`, or a negative message id) does sending fall back: first to inline-styled `TEXT` (`type=4`, keeping bold/italic/strikethrough/links/`@mentions`) and, if explicitly rejected again, to plain `TEXT` (preserving `@mentions`, `reply_in_thread`, and topic-group `isThreadGroupTopic` placement). If every attempt is explicitly rejected with no uncertain try, the gateway rejection (`err_code`/`err_msg`) is surfaced and the deduplication key is released; HTTP `5xx`, network failures, parse errors, or empty responses return an uncertain error, keep the deduplication key locked, and never retry, preserving at-most-once delivery.
- **Inbound `tag=49` read-back.** Received or echoed `POST` (`type=2`) messages carrying `MARKDOWN` (`tag=49`) decode `MarkdownProperty.content` alongside any `AT` spans and links in `normalize()`, preserving trailing AI-answer marks so assistant replies never re-trigger `/agent` and sanitizing unsafe HTML or URL schemes when rendered to Markdown.

## Pictures and files

`larkx_send` and `larkx_send_dm` take two optional arguments, `image` and `file`, each the absolute path of one local file on the hub's machine (`~/` is expanded). With either, `text` may be left out. Each goes as a message of its own, in this order: the text, the picture (an `IMAGE` message), the file (a `FILE` message). `reply_to` and `mentions` work as before: the text carries the mentions, and with `reply_to` every message goes into that topic.

| | `image` | `file` |
| --- | --- | --- |
| Accepted | PNG, JPEG, GIF, WebP, BMP, recognized by their first bytes (a picture in another format goes as `file`) | any ordinary file |
| Size | 1 byte to 10 MB | 1 byte to 30 MB |
| Shown on the card | name, format, pixel size, size, path, the first 12 hex digits of its SHA-256 | name, MIME type from the name, size, path, SHA-256 prefix |

**Confirmed first, uploaded after.** `actions.describe` reads the file, checks it and builds the card; it neither uploads nor sends. The card lists each file before the text, so nothing in the text can pass for a file line, and says that each item is a message of its own. The hub's card has no thumbnail field, so the picture's pixel size and digest stand in for a preview. Only `actions.do`, which the hub calls after the user approves, uploads, and it first reads every file again and refuses (sending nothing) when the file is no longer the one the card showed, or when it has no card for these exact arguments (the program restarted, or the card is older than a day). A card is good for one send. A refused or expired confirmation never reaches `actions.do`, so nothing is uploaded.

**Uploading.** The pinned LarkAgentX can download message resources but not upload them; the program uploads the way the web client does (as LarkAgentX's later releases do), with the generated classes of the pinned commit and the session's cookies, on the region's file host (inside `*.feishu.cn` or `*.larksuite.com`, already in the manifest's network list): a picture is one `POST /api/image`; a file is `/upload/create`, then 4 MB parts to `/upload/part`, each checked against its CRC-32, then `/upload/complete`. Redirects are not followed. An upload alone is seen by nobody.

**Order and failures.** Every file is uploaded before any message is sent. An upload that fails sends nothing, says which file and why (an HTTP status or an error type, never an address or the content), and leaves the request free to run again. After that, the usual rule holds: once a message may have gone out, the request is never run again. When the text's result is unknown, no picture or file follows. When a picture or file message's result is unknown, the error says what was sent, which item is uncertain and which were not sent, and the same request answers with that from then on. Feishu's answer with a negative message id is a refusal.

**Which files.** These checks catch a wrong path, not a determined program: the program runs as the hub's user, and the phone confirmation stays the real gate.

- An absolute path, one line: control characters (line breaks, tabs, direction overrides) are refused, as they could forge a line of the card.
- An ordinary file, opened without following a symbolic link (`O_NOFOLLOW`) and checked on that descriptor, which is also what is read: a symbolic link, a directory, a device, a pipe, an empty file or one over the limit is refused. A symbolic link in a parent directory is followed, and the resolved path is checked again.
- Never from credential or state locations, by path component in any case: `.ssh`, `.gnupg`, `.aws`, `.azure`, `.kube`, `.docker`, `.password-store`, `.persona` (the hub's whole directory, so save a file elsewhere first), `.larkx`, `.lark-cli`, `.claude`, `.codex`, `.config/gcloud`, `.config/gh`, `.config/op`, `.config/shared-agent-config`, `.local/share/keyrings`, `Library/Keychains` and `Library/Cookies`; never from `/proc`, `/sys`, `/dev`, `/run`, `/etc` or `/var/run`; never this program's data directory (`larkx.db`, the LarkAgentX copy).
- Never a file named like a credential: `.env`, `.env.*`, `*.env`, `.netrc`, `.git-credentials`, `.npmrc`, `.pypirc`, `.pgpass`, `credentials`, `credentials.json`, `hub.json`, `authorized_keys`, `known_hosts`, `id_rsa`/`id_ed25519`/`id_ecdsa`/`id_dsa` and their variants, and the suffixes `.pem`, `.key`, `.p12`, `.pfx`, `.jks`, `.keystore`, `.kdbx`, `.keychain`, `.keychain-db`, `.gpg`, `.asc`, `.ppk`, `.ovpn`.

## Command hooks

Deterministic commands of your own, such as `/todo` or `/note`, in any Feishu chat: the program posts each one to a web address you run, without the assistant and without a model call. It is an alternative to running a second unofficial Feishu client next to this one.

| Setting | Default | Meaning |
| --- | --- | --- |
| **/命令 Hook** (`command_hooks`) | empty (off) | Up to 20 commands: a slash, then a letter or digit, then letters, digits, `_` or `-`. Matched like `/agent`: case aside, followed by a space, a colon, a line break or nothing, so `/todos` is not `/todo`. `/agent` stays the assistant's and is refused. |
| **Hook 地址** (`command_hook_url`) | none | Where commands go: `https://` to any host, or `http://` to this machine's loopback (`127.0.0.1`, `localhost`, `[::1]`). No user name, password or fragment. Redirects are not followed. |
| **Hook 附带上文** (`command_hook_context`) | 0 | How many messages from before the command, in the same chat, go with it (0–20). They may include other people's messages. |
| **Hook 附带引用** (`command_hook_quote`) | on | When the command replies to a message the program has kept, that message goes with it. |
| **Hook 签名密钥** (secret `command_hook_secret`) | none | Kept in the hub's encrypted secret store. When set, every request is signed (below). |

**Which messages.** The same guards as `/agent`: only your own text or rich-text message, received live within 10 minutes of being sent. Someone else's message never fires a hook, even when it mentions you or starts with the command; neither do fetched history (catch-up after a reconnect, older pages), messages ending with the AI-answer mark, or anything else. Each message id fires at most once, across reconnects and restarts. A message that matches a hook is not an `/agent` request too, even with a self-mention in it, and the assistant never answers it. With hooks off, or when their settings cannot work, commands are ordinary messages; the connector's status then says why.

**The request.** An asynchronous `POST` with `Content-Type: application/json`; the long connection never waits for it.

```json
{
  "delivery_id": "<32 hex characters, the same for every try of one message>",
  "command": "/todo",
  "text": "buy milk",
  "raw_text": "/todo buy milk",
  "message": {"id": "<message id>", "chat": "<chat id>", "chat_kind": "group", "chat_name": "<chat name>",
              "root": "<topic root id or empty>", "parent": "<replied message id or empty>", "at": "2026-01-02T03:04:05Z"},
  "quote": {"id": "<message id>", "sender_name": "<name>", "mine": false, "text": "…", "at": "…"},
  "context": [{"id": "<message id>", "sender_name": "<name>", "mine": false, "text": "…", "at": "…"}]
}
```

`text` is what follows the command; `raw_text` is the message from the command on. `quote` and `context` are there only when the settings ask for them and there is something to send. For rich text, a command on the line under the title counts, as for `/agent`.

Headers: `X-Larkx-Timestamp` (Unix seconds of this try), `X-Larkx-Delivery` (the `delivery_id`), and, with a secret, `X-Larkx-Signature: sha256=<hex>`, the HMAC-SHA256 keyed with the secret over the timestamp, a dot and the raw body. A receiver checks it and the timestamp's age, and drops a `delivery_id` it has handled:

```python
import hashlib, hmac, time

def verified(secret: bytes, headers, body: bytes, most_seconds=300):
    timestamp = headers["X-Larkx-Timestamp"]
    want = "sha256=" + hmac.new(secret, timestamp.encode() + b"." + body, hashlib.sha256).hexdigest()
    return hmac.compare_digest(want, headers.get("X-Larkx-Signature", "")) and abs(time.time() - int(timestamp)) <= most_seconds
```

**Answers and retries.** A `2xx` answer is a delivery. A failed connection, a timeout (10 s per try), `429` or `5xx` is tried again after 2, 5 and 15 seconds, at most four tries in all; any other answer, a redirect included, ends it. The log says only the command and the outcome (`command hook /todo delivered (HTTP 200)`), never the text, the address or the secret. Nothing is posted back to Feishu: a receiver that wants to answer does it its own way.

**Network and sandbox.** The manifest asks for the address you set (`config:command_hook_url`, HTTPS) and for `host.persona.internal`. In the sandbox, an `http://` loopback address is reached as `host.persona.internal` with the same port, which the hub's egress proxy connects to this machine's loopback; an `https://` address keeps its host, so the certificate still matches.

## Not there yet

LarkAgentX's `client.api()` reaches over 2,200 gateway commands, so most of this is wiring:

- Listing every chat: the program knows the chats it has seen a message in since sign-in. Older ones appear with their next message, or through `larkx_search`.
- The other person of a direct chat seen only through the user's own messages (the chat with oneself among them): it is named once they write.
- The app's Feishu chat page (`/api/v1/lark/…`): it would have to take over the `lark` connector's `api`.
- Docs, Moments, pins, reactions, Feishu's own encryption, read state, rich-text posts with inline pictures, videos, and several pictures or files in one call.

## Structure

| File | Contents |
| --- | --- |
| `bin/larkx` | The launcher: `python3` with `src/` on the path. Starting needs nothing installed. |
| `src/larkx_persona/wire.py` | One JSON message a line; each request runs on its own thread, so a handler can call back into the hub. |
| `src/larkx_persona/main.py` | Handshake and namespaces. stdout is the protocol only; a library's `print` goes to the log. |
| `src/larkx_persona/connector.py` | Every connector method; knows nothing of LarkAgentX. |
| `src/larkx_persona/outbound.py` | Pictures and files to send: the path, type and size checks, the card's lines, the digest the send is checked against. No network. |
| `src/larkx_persona/hooks.py` | Command hooks: the settings, matching a command, the address, signing, and the POST with its retries. |
| `src/larkx_persona/store.py` | SQLite: `status` and `inbox.collect` answer from here, apart from the bounded mute and reaction refreshes; send deduplication. |
| `src/larkx_persona/real.py` | LarkAgentX: download and check it, install the dependencies, keep the sign-in in the hub, hold the long connection, upload pictures and files and send them. Its log carries message bodies, so only where an error happened is kept. |
| `src/larkx_persona/upstream.json` | LarkAgentX's repository, pinned commit, archive URL and each file's SHA-256. |
| `src/larkx_persona/fixture.py` | A fake backend with synthetic data, used only when a test sets `LARKX_PERSONA_BACKEND=fixture` (an installed extension never gets that variable). |

## Tests and verification

```sh
(cd extensions/larkx && python3 -I -B -m unittest discover -s tests)
```

`scripts/ci.sh` runs these (step `python`). `tests/test_connector.py` covers what the conformance test does not call: `actions.do`, `inbox.reply`, failed and uncertain sends, sign-in and expiry, pruning. `tests/test_agent.py` covers `/agent`: what is handed over, what is not, the topic a group request carries, and `channel.send` once per ref. `tests/test_hooks.py` covers command hooks: which messages fire one and which never do, once per message, the payload, the signature, retries and refusals, the address rules and the sandbox name, against a recorder and a local HTTP server. `tests/test_media.py` covers pictures and files: the path, type, size and credential checks on synthetic files, the card, that nothing is uploaded before `actions.do`, that a changed file or a missing card sends nothing, the sending order, topics, direct messages and every failure. `tests/test_upstream.py` checks the download and its file-by-file check against a synthetic archive, and that `upstream.json` and `requirements.txt` pin everything. `tests/test_real.py` decodes a synthetic push with the real LarkAgentX, checks the uploads' requests and the picture and file messages against its generated classes, and checks the sign-in never reaches a file; it needs the directories the program downloads on first start (see the top of the file) and skips without them.

The conformance tests live in Persona, whose `internal/` packages only it can import: the real Python program on the fake backend passes `plugin/conformance.Check` and `CheckProgram`, and the channel passes `channel/conformance.Check`.

```sh
scripts/package.sh larkx   # the packaged manifest: the source one carries the market-only "icon"
LARKX_PERSONA_BACKEND=fixture PERSONA_TEST_CONNECTOR_PROGRAM="$PWD/dist/larkx/bin/larkx" \
  go -C <persona>/server test ./internal/connector/conformance -run ConnectorProgramLive -v
```

A real account can only be checked by hand: scan, receive a message, send one to yourself, `/agent` in a chat, sign out.
