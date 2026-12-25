# OpenAI-compatible providers for theEngine

Use these examples with [saved connections](../README.md#saved-connections). The list draws on [Models.dev](https://models.dev/) and the provider guides linked below. Compatibility varies by model and provider. Confirm the endpoint for the account, plan and region before entering a key. Only enter a key issued for or authorized for that endpoint.

## Direct model APIs

| Provider | Base URL or setup guide |
| --- | --- |
| OpenAI | `https://api.openai.com/v1` |
| [Meta Model API](https://dev.meta.ai/docs/quickstart) | `https://api.meta.ai/v1` |
| [Google Gemini](https://ai.google.dev/gemini-api/docs/openai) | `https://generativelanguage.googleapis.com/v1beta/openai` |
| [DeepSeek](https://api-docs.deepseek.com/) | `https://api.deepseek.com` |
| Mistral AI | `https://api.mistral.ai/v1` |
| xAI (Grok) | [Check Chat Completions availability for the model](https://docs.x.ai/developers/rest-api-reference/inference/chat) |
| [Cohere](https://docs.cohere.com/docs/compatibility-api) | `https://api.cohere.ai/compatibility/v1` |
| [Perplexity Sonar](https://docs.perplexity.ai/guides/chat-completions-guide) | `https://api.perplexity.ai` |
| Alibaba Cloud Model Studio (Qwen) | `https://dashscope-intl.aliyuncs.com/compatible-mode/v1` for the international endpoint |
| Moonshot AI (Kimi) | `https://api.moonshot.ai/v1` |
| Z.ai (GLM) | `https://api.z.ai/api/paas/v4` for the standard API |
| MiniMax | [OpenAI SDK setup](https://platform.minimax.io/docs/api-reference/text-openai-api) |
| Inception | `https://api.inceptionlabs.ai/v1` |
| Upstage | `https://api.upstage.ai/v1/solar` |

## Hosted inference and gateways

| Provider | Base URL |
| --- | --- |
| OpenRouter | `https://openrouter.ai/api/v1` |
| [Groq](https://console.groq.com/docs/openai) | `https://api.groq.com/openai/v1` |
| [Together AI](https://docs.together.ai/docs/openai-api-compatibility) | `https://api.together.ai/v1` |
| [Fireworks AI](https://docs.fireworks.ai/tools-sdks/openai-compatibility) | `https://api.fireworks.ai/inference/v1` |
| [Cerebras](https://inference-docs.cerebras.ai/resources/openai) | `https://api.cerebras.ai/v1` |
| SambaNova | `https://api.sambanova.ai/v1` |
| NVIDIA NIM | `https://integrate.api.nvidia.com/v1` |
| [Hugging Face Inference Providers](https://huggingface.co/docs/inference-providers/en/index) | `https://router.huggingface.co/v1` |
| [DeepInfra](https://deepinfra.com/docs/openai_api) | `https://api.deepinfra.com/v1/openai` |
| [Vercel AI Gateway](https://vercel.com/docs/ai-gateway/sdks-and-apis/openai-compat) | `https://ai-gateway.vercel.sh/v1` |
| Ollama Cloud | `https://ollama.com/v1` |
| Nebius Token Factory | `https://api.tokenfactory.nebius.com/v1` |
| Baseten | `https://inference.baseten.co/v1` |
| SiliconFlow | `https://api.siliconflow.com/v1` |
| Novita AI | `https://api.novita.ai/openai` |
| Chutes | `https://llm.chutes.ai/v1` |
| Requesty | `https://router.requesty.ai/v1` |

## Account-specific endpoints

Azure OpenAI, [Amazon Bedrock Mantle](https://docs.aws.amazon.com/bedrock/latest/userguide/bedrock-mantle.html), Google Vertex AI, Cloudflare Workers AI and GitHub Models may require a resource URL, region, deployment ID, account ID or scoped token. The picker supports bearer tokens. It cannot sign in to cloud accounts or renew tokens automatically.

## Local and self-hosted servers

[Ollama](https://docs.ollama.com/api/openai-compatibility) normally uses `http://localhost:11434/v1`. [LM Studio](https://lmstudio.ai/docs/developer/openai-compat) normally uses `http://localhost:1234/v1`. Other options include llama.cpp, MLX-LM, vLLM, SGLang, LocalAI and LiteLLM Proxy. Use the URL of the running server.

## Compatibility checks

Test ordinary chat, streaming and tool calls for each model before claiming coding support. Model discovery is optional. A missing model list should still allow entry of a model ID. An authentication error should prompt the user to check the key and URL.
