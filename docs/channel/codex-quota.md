# Codex quota for channels

This page describes the `hongyi-zhao/new-api` branch of the fork of
`QuantumNous/new-api`. The official project remains the upstream for releases.

The channel table shows the **remaining** quota, available windows and
reset times for eligible Codex accounts. A weekly window can appear by
itself. Opening details reuses a fresh reading from the row. Checking an
account reads its usage without making a model request or redeeming a reset.

A visible, online table normally refreshes every 15 seconds. The action by
a timestamp checks that one account immediately and starts its next interval
from the click. Pending reads are shared. A server retry deadline still
applies. Manually disabled channels and multi-key channels lack this action.

## Maintaining this branch

Use `origin` for the official project and `fork` for the personal repository.
Compare the full SHA of `hongyi-zhao/new-api` with the published branch
before packaging. Build the web console and Go executable from that same
commit. Keep the previous installation available until the new one passes
the version and service checks.

The channel tests cover refresh timing, visibility and detail reuse.
From `web` with locked dependencies installed, run
`bun run test src/features/channels/components/__tests__/codex-live-usage.test.tsx`.
