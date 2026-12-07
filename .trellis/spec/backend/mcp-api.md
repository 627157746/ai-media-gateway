# MCP Tools

## Scope

The MCP endpoint gives Agents access to the gateway's media operations on the existing listener. It goes through the same model resolution, failover, dry-run, generation logs, and video task affinity as the `/v1` API.

## Signatures

- `mcpserver.New(api http.Handler, maxBodyBytes int64) http.Handler`
- `POST /mcp` uses stateless Streamable HTTP. Requests use `Authorization: Bearer <gateway key>` and MCP JSON-RPC. There is no HTTP session to retain or close.
- The official, pinned `github.com/modelcontextprotocol/go-sdk` (v1.9.0, published 2026-11-17) implements version negotiation, transport, JSON-RPC, and inferred input schema validation.

## Contracts

| Tool | Required arguments | Media handler | Result |
|---|---|---|---|
| `list_models` | none | `GET /v1/models` | structured JSON |
| `list_voices` | `model` | `GET /v1/audio/voices?model=…` | structured JSON |
| `generate_image` | `model`, `prompt` | `POST /v1/images/generations` | image content or URL text |
| `edit_image` | `model`, `prompt`, `images` | `POST /v1/images/edits` | image content or URL text |
| `create_video` | `model`, `prompt` | `POST /v1/videos` | structured task JSON |
| `get_video` | `id` | `GET /v1/videos/{id}` | structured task JSON |
| `generate_speech` | `model`, `input` | `POST /v1/audio/speech` | audio content |

Reference media are HTTP(S) URLs or data URLs. Results backed by an upstream image URL are passed through as text. Video results with a downloadable asset use `download_path`, relative to the gateway origin. The client downloads directly from `GET /v1/videos/{id}/content` using the gateway key. Structured JSON is also rendered as text for clients that only consume MCP content blocks.

## Validation and errors

| Condition | Result |
|---|---|
| Missing/invalid gateway key or admin token presented | HTTP 401 |
| Cross-origin browser POST disallowed by origin protection | HTTP 403 |
| Request exceeds `MAX_BODY_MB` | HTTP 413 |
| REST operation returns an error | MCP tool result with `isError: true` |
| Captured REST response exceeds 16 MiB | MCP tool result with `isError: true` |
| Video task reports `failed` or `cancelled` on successful poll | Status and error in the task object |

## Cases

- Good: `create_video` → retain `id` → poll `get_video` → download a completed artifact from the returned path.
- Base: `list_models` with empty arguments returns the same model list as REST, including an empty `data` array when nothing is configured.
- Bad: `edit_image` with an empty `images` array returns a tool error without forwarding a generation request.

## Tests

`internal/server/mcp_test.go` uses an in-process HTTP listener and fixture media to check discovery, gateway-key enforcement, argument validation, tool routing and result conversion, and the generation log path. Tests use no upstream credentials.

## Implementation boundary

- Wrong: Have a generic MCP tool accept any HTTP path or perform a loopback HTTP request with the caller's bearer token.
- Correct: Map tool names to a fixed set of media routes and call the authenticated request's in-process handler with its context. Reuse the existing request logger for generation entries.
