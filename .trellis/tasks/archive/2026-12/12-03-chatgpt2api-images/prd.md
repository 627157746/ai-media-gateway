# Integrate chatgpt2api image generation and editing

## Goal

Use the user's self-hosted chatgpt2api as an image provider in AI Media Gateway. Existing OpenAI-compatible clients should be able to generate and edit images using one gateway model mapped to upstream `gpt-image-2.6`.

## Background

- The supplied deployment returned HTTP 200 for an authenticated `GET /v1/models`, with `gpt-image-2.6` marked as an image model. No image jobs were run during planning.
- The gateway already exposes both image routes and can manage provider URLs, encrypted account credentials, and model mappings. The new provider should fit that workflow.

## Requirements

- Support `POST /v1/images/generations` for prompt-only generation and `POST /v1/images/edits` for editing with at least one reference image. Keep the existing routes and response envelope.
- Accept edit references through the gateway's existing multipart upload and JSON URL/data URL forms. Support the existing optional mask input.
- Forward `n` (1–4), `size`, and `quality`. Advertise verified Web aspect ratios plus `auto` and let clients request a ratio for both generation and editing without losing existing `size` compatibility. Support `b64_json` by default and upstream `url` when explicitly requested. Do not advertise unverified rendering controls.
- Let an administrator register the provider and model through the existing setup. Document the Base URL, account key and model fields. Store credentials via the existing encrypted account mechanism; never include the supplied key in source, task notes, examples, or logs.

## Out of Scope

Chat, speech, video, a generic OpenAI proxy, automatic catalog import, new UI pages, and changes to the running gateway's configuration or database. No change to existing providers' image behavior.

## Acceptance Criteria

- [x] The existing admin flow can select the `chatgpt2api` provider type and register `gpt-image-2.6` as one generation-and-edit model. `/v1/models` advertises its edit support and count limit.
- [x] A generation request through the gateway produces a non-empty OpenAI-style image result. Tests cover default/base64 and explicit URL responses, forwarding the known controls, and rejecting out-of-range counts without sending a job.
- [x] An edit request through the gateway produces a non-empty image result. Tests cover uploaded images, JSON URL/data URL input, optional masks, and rejection of an edit with no image.
- [x] Tests cover upstream authentication/rate limit errors and a timeout or unreadable successful response without silently duplicating a potentially paid job. Full Go tests, vet, and build pass.
- [x] Run one real generation and one real edit through an isolated gateway using the supplied deployment. Verify decodable image bytes and report both outcomes individually, with any upstream blocker explicitly identified.
- [x] Model discovery lists `auto` and exact Web ratio options; the built-in Playground labels that control as aspect ratio. Tests cover request mapping in generation JSON and edit JSON/multipart, explicit ratio precedence, legacy literal sizes, and rejection of unsupported ratios before POST.

## Verification Results

- `go test ./...`, `go vet ./...`, `go build` for `./cmd/gateway`, and `git diff --check` passed.
- The isolated gateway's admin API registered the provider, account and image model, and `/v1/models` reported `supports_edit=true` and `max_n=4`.
- Live generation with `n=1`: decoded PNG, 1254×1254, 1,078,273 bytes (41.7 s).
- Live multipart edit with `n=1`: decoded PNG, 1254×1254, 871,973 bytes (30.8 s).
- URL output, JSON references and masks were exercised by automated tests, not additional live jobs. No running gateway configuration or database was changed.
