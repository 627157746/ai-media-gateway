# MCP Tools

## Scope

The MCP endpoint gives Agents access to the gateway's media operations on the existing listener. It goes through the same model resolution, failover, dry-run, generation logs, and video task affinity as the `/v1` API.

## Signatures

- `mcpserver.New(api http.Handler, maxBodyBytes int64, dbPath, publicOrigin string) http.Handler`
- `POST /mcp` uses stateless Streamable HTTP. Requests use `Authorization: Bearer <gateway key>` and MCP JSON-RPC. There is no HTTP session to retain or close.
- `GET /mcp/images/{id}` uses the same gateway key to serve byte-backed MCP image results.
- The official, pinned `github.com/modelcontextprotocol/go-sdk` (v1.9.0, published 2026-11-17) implements version negotiation, transport, JSON-RPC, and inferred input schema validation.

## Contracts

| Tool | Required arguments | Media handler | Result |
|---|---|---|---|
| `list_models` | none | `GET /v1/models` with optional `?kind=` | structured JSON |
| `list_voices` | `model` | `GET /v1/audio/voices?model=…` | structured JSON |
| `generate_image` | `model`, `prompt` | `POST /v1/images/generations` | image URLs |
| `edit_image` | `model`, `prompt`, `images` | `POST /v1/images/edits` | image URLs |
| `create_video` | `model`, `prompt` | `POST /v1/videos` | structured task JSON |
| `get_video` | `id` | `GET /v1/videos/{id}` | structured task JSON |
| `generate_speech` | `model`, `input` | `POST /v1/audio/speech` | JSON download path and MIME type |

`list_models` accepts an optional string `kind`: `image`, `video`, or `speech`. When omitted or empty, all enabled models on enabled providers are returned. The REST handler applies the filter before resolving capabilities. Each matching model retains its capabilities, and no matches returns `data: []`.

Reference media are HTTP(S) URLs or data URLs. Both MCP image tools set `response_format: "url"` on the internal media request and return `{created, data: [{url, requires_gateway_key?}]}` as structured content and JSON text. For native HTTP(S) results, `url` is the upstream address. For inline image bytes, `url` is a relative gateway path and `requires_gateway_key` is `true`. The gateway serves original bytes and their detected MIME type for 15 minutes from a process-local cache. The cache holds up to 64 MiB and 1024 items. Server restarts clear it. The public REST image endpoints retain their existing response contract.

Speech returns only `{url}` as structured JSON and text. Forward native HTTP(S) audio URLs unchanged without fetching or caching. For byte-only results, stream to the database sibling directory mcp-audio and return an anonymous absolute URL based on the request host and TLS scheme. Local links expire after 15 minutes; sweep expired files at startup and every minute. Generation still requires the gateway key. REST speech still streams bytes.

Optional dual-entry deployments configure `MCP_PUBLIC_ORIGIN` only. When the incoming Host matches the public origin, native image and audio URLs on the successful attempt’s private-IP Base URL origin or under its provider’s explicit `media_url_prefix` directory become short-lived opaque gateway URLs. Other origins and native CDN results are unchanged. The relay only streams the registered asset, without redirects or forwarded credentials.

Video results with a downloadable asset use `download_path`, relative to the gateway origin. The client downloads directly from `GET /v1/videos/{id}/content` using the gateway key. List and video results also render structured JSON as a text block.

The server instructions and media tool descriptions direct the Agent to save successful results under its current project. Defaults are `.medias/images/` for image generation and edits, `.medias/audio/` for speech, and `.medias/videos/` for completed videos. A user-supplied destination takes precedence. The Agent writes the file and reports a project-relative path after verifying the save.

## Validation and errors

| Condition | Result |
|---|---|
| Missing/invalid gateway key or admin token presented | HTTP 401 |
| Cross-origin browser POST disallowed by origin protection | HTTP 403 |
| Request exceeds `MAX_BODY_MB` | HTTP 413 |
| REST operation returns an error, including an unknown `list_models` kind (HTTP 400) | MCP tool result with `isError: true` |
| Captured REST response exceeds 16 MiB | MCP tool result with `isError: true` |
| Empty or invalid image result, or insufficient capacity in the image cache | MCP tool result with `isError: true` |
| Unknown or expired gateway image URL | HTTP 404 |
| Video task reports `failed` or `cancelled` on successful poll | Status and error in the task object |

## Cases

- Good: `create_video` → retain `id` → poll `get_video` → download a completed artifact from the returned path.
- Good: for each MCP image, download `data[].url`. Resolve relative paths against the gateway origin and attach its key only to gateway downloads.
- Good: `list_models` with `{"kind":"video"}` lists only enabled video models on enabled providers.
- Base: `list_models` with empty arguments returns the same model list as REST, including an empty `data` array when nothing is configured.
- Bad: `edit_image` with an empty `images` array returns a tool error without forwarding a generation request.

## Tests

`internal/server/mcp_test.go` uses an in-process HTTP listener and fixture media to check discovery, gateway-key enforcement, argument validation, tool routing and result conversion, and the generation log path. Tests use no upstream credentials.

Image tool tests check the URL request option, native URL passthrough, original-byte downloads, gateway authentication, and mixed upstream results.

## Implementation boundary

- Wrong: Have a generic MCP tool accept any HTTP path or perform a loopback HTTP request with the caller's bearer token.
- Correct: Map tool names to a fixed set of media routes and call the authenticated request's in-process handler with its context. Reuse the existing request logger for generation entries.
