# OpenCode against PROxyLLM

OpenCode's custom providers are configured statically: it does **not** fetch
`/v1/models` for them, so the model list is written into `opencode.json`.

## 1. Install

Follow [opencode.ai/docs](https://opencode.ai/docs) for your platform.

## 2. Configure `~/.config/opencode/opencode.json`

```json
{
  "$schema": "https://opencode.ai/config.json",
  "provider": {
    "proxyllm": {
      "npm": "@ai-sdk/openai-compatible",
      "name": "PROxyLLM",
      "options": { "baseURL": "http://<proxy>:8080/v1" },
      "models": {
        "anthropic/glm-5.3": {},
        "ollamacloud/gpt-oss:20b": { "name": "GPT-OSS (via proxy)" }
      }
    }
  },
  "model": "proxyllm/anthropic/glm-5.3"
}
```

The `models` keys are the proxy's model ids; `model` names one of them with
the provider prefix.

## 3. Credential

The key belongs in `provider.proxyllm.options.apiKey`, which the installer
writes. To keep it in the CLI's credential store instead, run
`opencode auth login`, choose **Other**, enter `proxyllm`, and paste the
key.

## 4. Verify

Start `opencode`; `/models` lists the configured entries, and the first
request appears in the console's **Logs** page.

The shape above is the one OpenCode 1.19.5 reads; the
[OpenCode program profile](programs/opencode.md) records the pinned
release's configuration and wire behaviour. The proxy side does not depend
on the provider schema.

The installer generates the `models` blocks from `/v1/models`:
[CLI setup](cli-setup.md). A community discovery plugin exists but is not
required.
