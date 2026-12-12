---
name: fenfa
description: Operate a Fenfa multi-platform app distribution server. Use the remote MCP endpoint to list, inspect, create, update, publish, unpublish, and delete products, variants, and releases (admin tokens also list devices and events); use the standalone CLI to upload or batch-publish builds and for admin-only work such as iOS device registration, settings, and personal token management.
---

# Fenfa Agent Skill

Use `fenfa schema` for the live CLI command catalog, flags, exit codes, artifact detection rules, and release manifest schema, and MCP `tools/list` for remote tool schemas.

## Irreducible Operational Rules

1. **Keep secrets out of prompts, logs, and MCP arguments.** Supply the MCP credential via the host request header, and pass CLI credentials via saved profiles, `FENFA_TOKEN`, or `--token-stdin`. Never print a token returned by `fenfa token create` except to the person it belongs to.
2. **Know your credential.** A personal token (`ffp_...`) sees and fully controls only its assigned products plus products it creates; other products report "not found". Settings, devices, events, Apple registration, and token management need a configured admin token. Check with `fenfa auth status --json`.
3. **Use `--json` on CLI commands** and handle partial failures (exit `6` or `PRODUCT_PUBLISH_FAILED`) by preserving returned release IDs and retrying only failed uploads or `fenfa product publish <id> --json`.
4. **Preview batch publishes first** with `fenfa release publish ... --dry-run --json` before uploading binaries.
5. **Deleting is irreversible and needs explicit user intent.** Never pass `--yes` to CLI deletes, or call `fenfa_delete_*` over MCP, unless the user explicitly asked to delete that resource. MCP deletes require `confirm` to repeat the exact `prd_`/`var_`/`rel_` ID from `fenfa_inspect_product`.
6. **Coordinate remote MCP + build-host uploads safely:** find or create the product (`fenfa_list_products`, `fenfa_create_product`) and variants (`fenfa_ensure_variant`) over MCP, upload binaries from the build host with `fenfa release upload --variant <id> --json`, verify via `fenfa_inspect_product`, and call `fenfa_publish_product` only after user authorization. Publishing fails until a published variant has a release.
7. **Expect LAN-first uploads.** When the server names an office cache and the build host can reach it (`fenfa doctor --json` reports `upload.lan_cache`), `fenfa release upload|publish` hands the file to the cache. The result then has `lan_only: true`: office networks can install the release at once, and public downloads and update checks see it only after the cache finishes uploading it to S3, when `lan_only` turns false by itself. Tell the user it is office-only for now and do not upload it again. Once the cache has accepted a file, an error such as `ORIGIN_UNREACHABLE` may still have created the release. When the server keeps upload receipts (`upload_receipts` in its upload config), rerun the same command: it reports the release already recorded and uploads only if none was (in CI pass the same `--idempotency-key` on every attempt). Otherwise check `fenfa release list <product> --json` or `fenfa_inspect_product` before retrying. Pass `--no-lan-cache` only when the user asks to bypass the cache.
