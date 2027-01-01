# Image generation

`image_generate` creates one image in the chat's workspace. Any chat
provider with tool calling can request it. A vision-capable chat model
can also inspect the saved image. Generation uses a separately configured
OpenAI Images API project and never uses ChatGPT sign-in credentials.

## Enable one requester and thread

Set `Q_AGENT_IMAGE_API_KEY` in the q-agent service environment. Keep it
outside config.toml and the workspace. Add the following table to
config.toml, substitute your Telegram IDs and restart q-agent.

```toml
[image_generation]
provider = "openai"
model = "gpt-image-1-mini"
chat_id = 123456789
user_id = 123456789
topic_id = 0
```

In a private chat the two IDs match. In a group, specify the negative chat
ID, the authorized user's positive ID and the exact topic ID. Zero selects
the main conversation. Existing Telegram allowlists still apply. Group
members can see approval previews and share the workspace. Scheduled tasks
cannot generate images. Omit this table to keep the feature disabled.

Choose a model your API project can access. The supported models are
`gpt-image-1-mini`, `gpt-image-1` and `gpt-image-1.5`. All use the same
restricted options. An unsupported model or provider fails configuration
validation. Changing chat models leaves the generation provider unchanged.

## Generate, inspect and deliver

Ask “請生成一張橫式的水彩山景圖，確認後傳給我”. With tool discovery
enabled, the agent can look up `image_generate` and invoke it with

```json
{"prompt":"水彩山景，清晨薄霧","size":"1536x1024","format":"png","n":1}
```

1. Review the full prompt, model, dimensions, quality and format in Telegram.
   Only the requester's confirmation authorizes a paid request. It expires
   after ten minutes. The prompt and generation options go to
   `https://api.openai.com/v1/images/generations`.
2. The tool returns a relative path like `inbox/image-ABC.png`, width,
   height, format, byte count and delivery status. It accepts only one
   inline image matching the requested dimensions and format. Files share
   the 100 MB inbox quota and daily cleanup of entries older than 24 hours.
3. Use `view_image` with the returned path to send a preview to the selected
   vision model. Use [send_photo](file-delivery.md) with that path for
   delivery to the originating chat and topic. Generation alone saves a file.

## Cost and limits

- One attempt per interactive turn, including rejected prompts. Maximum
  1,000 Unicode characters, one low-quality image, PNG (default) or JPEG.
  Choose 1024x1024 (default), 1536x1024 or 1024x1536.
- Billing depends on the model, input and output tokens, quality and size.
  Check [OpenAI pricing](https://openai.com/api/pricing/) and manage
  aggregate spending in the API project. Chat and vision calls can have
  their own costs.
- The API timeout is 120 seconds within the task deadline. The response
  is capped at 14 MiB and the image at 10 MiB. Redirects, remote image
  URLs, automatic retries and provider fallback are disabled. A rate or
  quota error ends the attempt. Cancellation, timeout or storage failure
  after dispatch may still incur charges. Check project usage before
  requesting another generation.
