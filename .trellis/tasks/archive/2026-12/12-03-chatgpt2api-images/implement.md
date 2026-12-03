# Implementation and Verification Plan

1. Create the `chatgpt2api` adapter using the existing `provider.Call`, `media.ImageRequest`, result, and error helpers. Cover request validation, generation JSON, edit JSON/multipart, response encodings, malformed success and ambiguous failures with `httptest`.
2. Wire the adapter into `cmd/gateway`; add the provider-specific image capability declaration and a focused gateway test for both image routes and model capabilities. Reuse the existing admin controls and manually configurable provider/model records.
3. Add a README configuration and request example using credential placeholders. Explain that explicit URL output needs client reachability to the upstream; keep base64 as the portable default.
4. Run `gofmt`, `go test ./...`, `go vet ./...`, `go build -o .tmp/chatgpt2api-gateway.exe ./cmd/gateway`, and `git diff --check`. Confirm no live services or production databases were modified.
5. Start the built gateway on a free loopback port with an isolated `.tmp/` database and fresh gateway/admin secrets. Configure the upstream Base URL, account from the user-supplied key, and image model through admin endpoints. Run a single real generation (`n=1`), then a single multipart edit with a valid small PNG or the generated image. Check both payloads decode as actual images. Stop the temporary gateway, clean up credential-bearing smoke-test files, and report operational blockers separately from automated results rather than retrying ambiguous paid calls.

Rollback point: keep the new adapter isolated; no persisted schema changes. Preserve pre-existing worktree changes and existing provider behavior.
