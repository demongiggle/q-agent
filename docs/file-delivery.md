# Sending workspace files in Telegram

In a private chat or an authorized group topic, ask for the artifact
and the format you want. For example, “Make a spreadsheet of the expenses,
then send the XLSX and a PNG chart here.” No configuration change is needed.
In a group, everyone who can read the topic can see the attachment.
Topics in one chat share its workspace.

| Tool | Telegram format | Limit |
| --- | --- | --- |
| `send_file` | Document, preserving the original bytes | 20 MiB |
| `send_photo` | JPEG or PNG as a Telegram photo | 10 MiB |
| `send_audio` | MP3 or M4A | 20 MiB |
| `send_video` | MP4 with a video track | 20 MiB |

All four accept the same arguments. Only `path` is required.

```json
{"path":"reports/expenses.xlsx","filename":"Expenses.xlsx","caption":"December totals"}
```

Use a workspace-relative path or `/workspace/...`. A display filename
must keep the extension and contain no directory components. Captions
are plain text up to 1,024 characters. For photos the width plus height
must fit 10,000 pixels and the aspect ratio must be at most 20 to 1.
Use `send_file` for uncompressed delivery of supported media, PDF,
XLSX, DOCX, PPTX, or UTF-8 files with one of these extensions
`txt md csv tsv json html xml log yaml yml py go js css ics svg`.

## Delivery behavior

The destination comes from the interactive task. Scheduled runs,
background tasks and the locked stage after research recall cannot call
these tools. With discovery active, `send_file` stays available directly.
Look up the other three by name. A turn accepts up to ten distinct
attachments. Identical bytes in the same turn return `already_queued`.
Once a turn attempts an upload, local Markdown images in its final
answer are reduced to their alt text to avoid a second upload.

* `queued` means the private snapshot and queue entry are on disk. A
  later file edit or task cancellation does not retract the entry.
* A Telegram message ID confirms acceptance. The attachment itself is
  the confirmation in chat. The model receives no delivery receipt.
* A rejected upload or missing snapshot produces a failure notice.
  A timeout, ambiguous response or interrupted attempt produces a
  notice asking you to check the chat. Check before requesting a resend.
  Each attachment gets at most one attempt, including rate limits.
  A crash just before the network call can leave an unsent attachment
  marked uncertain. Later queued attachments and text still proceed.

The outbox holds up to 32 pending attachments across chats. Snapshots
are stored under the state directory in `uploads/` with mode 0600.
They are removed after completion. Startup checks the allowlist again
and removes orphaned snapshots. Drain this queue before downgrading
to a version without attachment support.

## File checks

Only regular, readable, single-link files under the chat workspace are
eligible. Symlinks, hidden components, traversal, common credential
filenames and files matching configured secret detectors are rejected.
Office packages are checked within 2,048 entries and 32 MiB expanded.
Media checks inspect headers and containers. They cannot guarantee
playability or detect every secret embedded in images, compressed PDF
streams or encoded data. Review sensitive artifacts before sharing.

## Inspect a chart before sending it

Ask the agent to check a chart for clipped labels or a screenshot for
layout problems before delivery. On a supported vision model it can call
`view_image` with `{"path":"reports/chart.png"}`. When discovery is active
this tool is available through `tool_search`. Viewing sends the preview to
the selected model. Sending it to Telegram requires a separate action.

* The same interactive chat, workspace and sensitive-file checks apply.
  Use a readable PNG or JPEG up to 10 MiB and 16 million pixels.
  The agent can inspect two images per task.
* The tool reports the original and preview dimensions. It re-encodes
  pixels as PNG, drops metadata and limits the long edge to 1,536 pixels.
  The original file stays unchanged. Instructions in images are untrusted.
* Preview bytes stay out of saved chat history, progress text and logs.
  They can count toward provider charges on subsequent model calls in
  the same task. Review screenshots for visible secrets before inspection.
* Provider metadata takes priority over known model names. SIWC uses
  the cached Codex catalog. For Ollama, OpenAI-compatible endpoints
  and OpenCode Go, run `/models` to refresh advertised capabilities for
  custom models. These are kept in memory for the current service and
  endpoint. Ordinary tasks make no extra discovery requests. OpenCode
  Go has a dedicated provider (not an OpenAI-compatible alias): its
  `/models` catalog supplies input modalities (including `image/*`
  tokens), the recommended wire route, reasoning options, and context
  limits, all shared across that service's tasks until restart.
* Without metadata, selected model names are recognized, including
  GPT-4o, GPT-4.1, GPT-5, Ollama LLaVA and Qwen3-VL, and OpenCode Go
  Kimi K2.5, Qwen3.5 Plus and GPT-5.6 Luna. Unknown aliases that do
  not advertise image input stay disabled. No configuration change is
  required.
