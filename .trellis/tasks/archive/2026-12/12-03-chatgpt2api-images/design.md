# Design: chatgpt2api image provider

## Boundaries

Add `internal/provider/chatgpt2api` and register it from `cmd/gateway`; no new public routes, database migrations, or dependencies. The admin provider selector gets its types from `/admin/provider-types`. Use an admin-configured provider Base URL and account credential via the existing `provider.Call` and HTTP client, including the existing direct-proxy option for a LAN deployment. Resolve the requested gateway alias to the configured upstream model through the existing pool. Declare the provider's verified edit, mask, count, and Web aspect ratio capabilities through `capabilities.size_mode` and `capabilities.sizes`. Treat `quality` as a hint, and do not confuse response encoding with image codec controls in the Playground.

## Wire Contract

- **Generation:** JSON to `/v1/images/generations`, using configured upstream `model`, `prompt`, `n`, optional `size`/`quality`, and `response_format`. Keep prompt-only generation separate from the edits route.
- **Editing:** `/v1/images/edits` with multipart for uploaded bytes, repeated `image` parts, and optional `mask`. Use the upstream JSON `images` shape for URL references, or pass URL references as supported multipart values alongside uploads. Preserve input order for multiple edit references. Use `media.Input` for typed image inputs; never fetch client-provided image URLs in the gateway or attach upstream credentials to them.
- **Aspect ratio:** Public requests accept `aspect_ratio` in generation JSON and edit JSON/multipart, or a ratio selected through the existing `size` control. An explicit `aspect_ratio` takes precedence. Use the [Demo's mapping](https://github.com/basketikun/chatgpt2api/blob/d26fcb98ea0f15b73ef19ac753bacf0344ce33b2/web/index.js#L536) for the exact Web ratios and forward only `size` to chatgpt2api. Preserve legacy literal `size` requests. Do not advertise the Demo's `2:3` or `3:2`; the Web line rounds these to different ratios.
- **Result:** Map upstream `data[].b64_json` and `data[].url` into `media.ImageResult`. Default to `b64_json`, as the upstream does. Explicit `url` returns an upstream link: it may only be reachable from the LAN, so document base64 for clients without LAN access. Detect unusable results instead of returning an empty success.
- **Errors:** Validate the vendor count bound and missing edit references before a POST. Preserve cancellation, classify explicit auth/quota/rate-limit and invalid-input statuses using existing gateway conventions, and honor `Retry-After`. Treat ambiguous failures after a POST (including unreadable success and timeouts after send) as final to avoid duplicate generation. Ensure error messages cannot expose the upstream key or request/image payloads.

## Evidence

- Upstream [README](https://github.com/basketikun/chatgpt2api/blob/d26fcb98ea0f15b73ef19ac753bacf0344ce33b2/README.md) and [image route/parser](https://github.com/basketikun/chatgpt2api/blob/d26fcb98ea0f15b73ef19ac753bacf0344ce33b2/internal/handler/ai.go#L474) establish the dual routes, JSON and multipart references, supported result forms, and 1–4 count validation. The [service](https://github.com/basketikun/chatgpt2api/blob/d26fcb98ea0f15b73ef19ac753bacf0344ce33b2/internal/service/ai.go#L343) applies masks to the input before submitting, so avoid claiming a separate vendor inpainting guarantee.
- `internal/openai/images.go` already normalizes client JSON and uploads into `media.ImageRequest` and formats the adapter result. `internal/capability/image.go` declares fallback capabilities; the generic fallback does not expose edit mode or the correct count.

## Rollout and Rollback

Configure the deployment explicitly in the admin UI after installation, without adding runtime defaults tied to a particular LAN or writing the key into the repository. Validate with an isolated gateway and database. Existing installations are unaffected until a new provider/model is enabled; disable it to roll back routing without touching other provider records.
