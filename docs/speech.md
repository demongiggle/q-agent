# Speech tools

Speech is optional. Any chat provider with tool calling can use the same
speech tools, including a local model. Choose [offline speech](#offline-speech)
or OpenAI Audio. The latter bills a separate API project. ChatGPT sign-in
credentials are never used for speech.

## Enable one Telegram scope

Install an up-to-date FFmpeg at `/usr/bin/ffmpeg` on the q-agent host
(including libmp3lame, AAC and Opus support). For Debian or Ubuntu use
`sudo apt install ffmpeg`. The host handles conversion even in sandbox mode.

Set `Q_AGENT_SPEECH_API_KEY` in the q-agent service environment. Keep the
key outside the workspace and config file. Add this table to config.toml,
substitute the Telegram IDs, and restart the service.

```toml
[speech]
provider = "openai"
chat_id = 123456789
user_id = 123456789
topic_id = 0
```

For a group, use its negative chat ID, the permitted caller's positive
user ID and the exact thread ID. Zero means the main conversation. Existing
Telegram allowlists still apply. Only interactive turns with an approval
keyboard qualify. Removing the table and restarting disables both tools.
An unsupported speech provider fails configuration validation.

## Offline speech

Install trusted local binaries at `/usr/local/bin/whisper-cli` (whisper.cpp)
and `/usr/local/bin/piper` (Piper CLI supporting `--output_raw`). Install
FFmpeg as above. Place model files outside any agent-writable workspace.
Use a multilingual Whisper model for Chinese and a compatible Piper voice
with its adjacent .onnx.json file. Match the sample rate in the voice
configuration. The default is 22050 Hz.

For local-only operation, replace the speech table and restart q-agent.

```toml
[speech]
provider = "offline"
chat_id = 123456789
user_id = 123456789
topic_id = 0
whisper_model = "/opt/models/ggml-small.bin"
piper_model = "/opt/models/zh_CN-huayan-medium.onnx"
piper_sample_rate = 22050
```

Either model can be omitted to expose only the other direction. Local
mode needs no OpenAI key. A deployment using `provider = "openai"` can
also set the model paths in its existing table, then switch to offline
processing with the confirmed [standing instruction](standing-instructions.md)
`/rules speech offline_only`. Missing local capabilities stay unavailable.
There is no automatic fallback in either direction.

The local executables run on the host with a restricted environment,
fixed arguments, piped audio or text and a 120-second timeout. Whisper
reads WAV from stdin. Piper uses the configured voice, so omit `voice`.
File, duration, text, confirmation and delivery limits still apply.
The operator supplies both programs and models. No model download occurs.
Local speech processing still sends the transcript to your chosen chat
model. Telegram carries messages, confirmation previews and uploads.
Select a local chat provider as well if the transcript must remain local.

## Try it with OpenAI

1. Reply to a Telegram voice message with “請把這則語音轉成逐字稿”.
   The agent can call `speech_to_text` with
   `{"path":"inbox/voice.ogg","language":"zh"}`. Omit language for
   automatic detection or mixed languages. An explicit hint takes a
   lowercase two-letter language code.
2. Check the file and duration in the Telegram preview. Approval sends
   the captured audio to OpenAI Whisper. The transcript goes to your
   selected chat model as untrusted tool output. Check names and numbers.
3. Ask “請用 nova 念出「明天早上九點開會」並把 MP3 傳給我”.
   `text_to_speech` accepts
   `{"text":"明天早上九點開會","voice":"nova","format":"mp3"}`.
   Review the full text before approving. The tool returns a generated
   workspace path. [send_audio](file-delivery.md) queues it for delivery
   to this chat and thread. Identify the speech as AI-generated.

Available voices are alloy (default), echo, fable, onyx, nova and shimmer.
Output formats are MP3 (default) and M4A. Generation alone leaves the
artifact in the inbox without sending it.

## OpenAI data and cost controls

- Each interactive turn allows one paid transcription and one paid synthesis,
  each with separate, single-use Telegram approval. A rejection consumes
  that attempt. Approvals expire after ten minutes. Group members can see
  approval previews and share the chat workspace.
- Input is limited to 8 MiB and 120 seconds of decoded audio. Supported
  inputs include OGG Opus or Vorbis, MP3 and PCM WAV. Local FFmpeg reads
  the first audio track via a pipe. Near-zero samples throughout produce
  an empty transcript locally. This check cannot distinguish background
  noise from speech. The service receives mono 16 kHz WAV and an optional
  language hint at `https://api.openai.com/v1/audio/transcriptions`
  (whisper-1). The model receives at most 8 KiB of tool output.
- Synthesis sends up to 600 Unicode characters and the selected voice to
  `https://api.openai.com/v1/audio/speech` (tts-1). Returned 24 kHz PCM
  is capped at 120 seconds and encoded locally to at most 2 MiB.
- Conversion has a 15-second timeout per invocation. API requests use a
  direct HTTPS connection with a 60-second timeout, no redirects and no
  automatic retries. Cancellation after dispatch, output rejection or an
  inbox write failure may still incur charges. Limits apply per turn.
  Check current provider pricing and manage total spending separately.
- Conversion buffers stay in memory. Input attachments and synthesized
  files share the 100 MB inbox quota and daily cleanup of files older than
  24 hours. Queued uploads use the normal delivery outbox. Telegram,
  chat history and external providers have their own retention policies.
  Review recordings before sharing them. Secret scanning cannot reliably
  detect credentials spoken aloud.
