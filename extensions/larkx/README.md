# Feishu through LarkAgentX (larkx)

Use Feishu as yourself through [LarkAgentX](https://github.com/cv-cat/LarkAgentX). Sign in to the Feishu web client with a QR code, receive every message over its long connection into the inbox and the knowledge base, and send as yourself after you confirm the full text on the phone. Write `/agent <what to do>` in any chat to hand it to the assistant. The answer is posted as you and marked as an AI answer. The **/agent 触发前缀** (`agent_prefix`) setting changes the trigger prefix. It must start with a single `/` and be 2–32 characters with no whitespace, control characters or colons. A blank or invalid value keeps `/agent`. The **/agent 回复末尾** (`agent_reply_suffix`) setting changes the closing line. A blank suffix or one shorter than 4 characters keeps the default. The extension runs as a Python program.

Read this before installing:

- **Hub compatibility.** larkx 0.4.22 requires Persona Hub build `202611250000` or later and groups settings into connection, channel, inbox, and advanced sections. The official catalog keeps larkx 0.4.1 available for earlier Hubs.
- **Local message retention.** Received messages are cached locally in `larkx.db` (mode 0600) for **本地消息保留天数** (`message_retention_days`, 1–365 days, default `30`), then pruned daily (and once after startup) on the connector's existing announcement loop—even when knowledge-base archiving is disabled. When knowledge-base archiving is enabled, unarchived messages wait for the hub's archive cursor before age-based pruning deletes them. Deleting cached messages does not affect sending, and paging older history still reads from Feishu on demand.
- **Unofficial protocol.** LarkAgentX reverse-engineers the Feishu web client. It can break whenever Feishu changes, it may not fit Feishu's terms of use, and the account can be flagged. Whether to use it is the account owner's call; for a company account, check the company's rules first.
- **Not in the package.** LarkAgentX has no license, so neither this repository nor the package carries its code. On first start the program downloads it from GitHub at the commit in [`src/larkx_persona/upstream.json`](src/larkx_persona/upstream.json) and checks every file's SHA-256, then installs its dependencies from the hash-locked [`requirements.txt`](requirements.txt).
- **The sign-in is a full web session.** It stays in the hub's encrypted secret store, never in a file or the log.

- [Extension guide](../../docs/extensions/larkx.md)
- [Installation](../../docs/installation.md)
- [Development and tests](../../docs/development.md#add-a-python-extension)
- [Manifest](persona-extension.json)

## Send real mentions

`larkx_send` accepts `mentions: [{id, name}]` using the exact person or bot and numeric id returned by `larkx_members` or `larkx_search`; write `@name` literally in `text` for each target. It builds a rich-text AT element and the notification user-id list, so the target gets a real mention rather than plain text. Without `mentions`, an @name stays ordinary text and the original send path is unchanged. Assistant replies resolve exact names from the chat's member/bot roster (via `PullChatChattersRequest`) as well as recent senders and historical mentions; unknown or ambiguous names are never guessed.

## Send Markdown rich text

`larkx_send`, `larkx_send_dm`, `inbox.reply`, `/agent` replies, and pushes support Markdown formatting (`capabilities.format: "markdown"`). When `text` uses headings, bold/italic/bold-italic, strikethrough, inline code, fenced code blocks, blockquotes, lists, horizontal rules, tables, or `[label](https://...)` links, it is sent as a Feishu `POST` (`type=2`) message with native `MARKDOWN` (`tag=49`, `MarkdownProperty`) elements; plain messages, `snake_case` identifiers, and bare URLs keep the original single-`TEXT` path (except when opening a new topic in a topic-mode group, which sets `isThreadGroupTopic=True`). When combined with `mentions`, `@name` lines emit `P`/`AT` rich-text elements alongside native `MARKDOWN` blocks. Explicit `4xx`/non-zero-status/negative-id gateway rejections fall back to inline `TEXT` and then plain `TEXT` without retrying on HTTP `5xx`; if all attempts are explicitly rejected, the gateway rejection is reported without locking the send key, while uncertain failures keep the at-most-once guard. Incoming `tag=49` messages decode cleanly on read-back. Details are in the [extension guide](../../docs/extensions/larkx.md#markdown-rich-text-sending).

## Send pictures and files

`larkx_send` and `larkx_send_dm` also take `image` and `file`: the absolute path of a local picture (PNG, JPEG, GIF, WebP or BMP, up to 10 MB) or file (up to 30 MB) on the hub's machine. `text` is then optional; the text, the picture and the file each go as a message of their own, in that order, and `reply_to` puts all of them in the topic. The phone confirmation lists each file's name, type, size, path and SHA-256 prefix before the text. Nothing is uploaded until the user approves, and a file that changed after the card is not sent. Symbolic links, directories, devices, empty or oversized files, credential locations (`.ssh`, `.env`, private keys, the hub's `.persona` directory, this extension's data and the like) are refused. Details are in the [extension guide](../../docs/extensions/larkx.md#pictures-and-files).

## Invoke the assistant by mentioning yourself

Write your configured trigger prefix (default `/agent`, set via `agent_prefix`), such as `/agent <what to do>`, or mention your own signed-in Feishu account with a real rich-text @ tag in your own message. The @ tag is removed from the request. A mention without any other text uses the same context-based request as an empty trigger-prefix message.

Only your own fresh live messages qualify: another person mentioning you does not invoke the assistant, and a reply ending with the configured AI-answer marker is ignored. Typing an `@name` as plain text is not a mention. Set **@自己唤起助手** (`agent_mention`, enabled by default) to `false` to allow only the configured trigger prefix (`agent_prefix`, `/agent` by default).

## Per-topic conversations

In both groups and direct chats, a new request outside a topic or reply chain starts a fresh assistant conversation. A later request in that topic or reply chain continues the same conversation; sending `/new` with the configured trigger prefix (for example `/agent /new`) there starts that thread over without changing the channel's default target. A topic group works the same way, one conversation per topic. Set **群聊与私聊各开对话** (`agent_group_topics`, enabled by default; key name kept for hub compatibility) to `false` to send both group and direct-chat requests to the channel's target (the main chat by default). This needs a hub with per-thread conversations for extension channels; an older hub sends every request to the target. Note that when **Settings › Labs › `integrations_v2`** is enabled on the hub with an explicit `thread_mode` (`per_topic` or `per_group_and_topic`), the hub currently still routes direct-chat (`chat_kind: "direct"`) requests to the channel's default target.

**Reply placement.** With **/agent 话题回复** (`agent_reply_in_thread`, enabled by default) on, answers to requests outside a topic open a thread. When your request quotes another message in the main chat stream, **/agent 引用回复落点** (`agent_quoted_reply_target`) controls where the thread opens. The default `request` places the reply under your own request. Set it to `quoted` to use the quoted message's root when available, with your own request as the fallback. This applies in regular groups and direct chats, whether you use the trigger prefix or mention yourself. A request written inside an existing topic, including a topic in a direct chat, is always answered in that topic, under its root.

With `agent_reply_in_thread` disabled, answers outside a topic quote your own request in the main chat stream for either target setting. Requests already inside a topic stay in that topic, and topic groups keep their native topic replies. `agent_group_topics` and channel `thread_mode` control assistant conversation routing independently of Feishu reply placement.

## Command hooks

List your own commands, such as `/todo` and `/note`, in **/命令 Hook** (`command_hooks`) and set **Hook 地址** (`command_hook_url`). Your own fresh message that starts with one of them then goes to that address as a JSON POST instead of to the assistant, once per message, without a model call: an `https://` address anywhere, or `http://` on the hub's machine (reached as `host.persona.internal` in the sandbox). The same guards as `/agent` apply: other people's messages, fetched history and AI answers never fire a hook. Set **Hook 签名密钥** (`command_hook_secret`) to sign every request with `X-Larkx-Signature: sha256=<HMAC-SHA256>`; **Hook 附带上文** and **Hook 附带引用** add the messages before the command and the one it replies to. The payload, the signature and the retries are in the [extension guide](../../docs/extensions/larkx.md#command-hooks).

## Pushes

Turn on the channel's "Send notifications here too" (推送也发到这里) or "Sync main chat" (同步主对话) switch in the app to get what comes after an answer, such as a background task's report. Pushes go only to your own Feishu chat with yourself, never to a group or anybody else's chat, and end with the AI-answer marker.

## Scoped Agent communication (0.4.21)

The `outbound_send` connector capability integrates with the hub's owner-approved sender flow and scoped Agent communication grants ([core integration](https://github.com/nwverse/persona/pull/22499)). Adding this capability may require approving the extension upgrade. It does not enable the hub's default-off Agent communication setting or create a grant.

`connector.outbound.prepare` is read-only: it verifies an **existing conversation id**, offers the signed-in user identity, and classifies the verified destination as `owner_dm` or `group`. It never searches for a substitute or guesses from cached messages. Unknown conversation ids and signed-out accounts return a disabled option. As of 0.4.21, a numeric **user id** from a scoped communication grant may instead be resolved through `chats.CheckP2PChatsExistByUser` (`chatterChatMap`), a read-only lookup that does not create a chat. The returned conversation is then independently verified as `owner_dm`; a missing mapping, group destination or changed mapping at send time is refused. Conversation ids from `larkx_chats` remain valid. Person ids from ordinary `larkx_send` flows are not automatically accepted outside this owner-authorized transport.

`connector.outbound.send` rechecks the selected account, destination and chat scope, then sends once per `request_key`. Claims and confirmed delivery references survive restarts in the existing extension database. A missing response or message id is `unknown`; that request is never resent automatically. Reusing a confirmed key for different content is refused. Explicit numeric person mentions are supported; everyone mentions, quoted replies and thread replies are refused by this transport. Existing phone-confirmed tools and `/agent` replies retain their behavior.

For a user-id resolution, the connector additionally reads the conversation's chatter list and requires the exact expected member set: the signed-in account and that recipient, or only the signed-in account for a self-chat. Missing members, bots or third parties, an incomplete/paginated response, and metadata failures refuse the send. Numeric ids must be ASCII decimal; Unicode digits and superscripts never reach the user-id lookup. If either a former conversation id or a user-id lookup cannot be verified, the error mentions both possibilities.

The hub checks the exact Agent session, recipient allowlist, expiry, revocation, task lifetime and group permission before calling this transport and records its audit. The connector does not create or enlarge grants. `thread.page` already reads the conversation's locally received messages, including new long-connection events; it does not mark messages read. It is not a promise of an immediate remote-history refresh during connection loss.

Tests use synthetic backends only. Installing, activating the hub setting, creating a grant and sending to a real recipient are separate owner-approved steps; source/mock test success is not live end-to-end acceptance.
