---
title: UTCP discovery and direct execution
audience: internal
status: stable
area: design
sinceVersion: 0.33.0
owner: znas
---

# UTCP discovery and direct execution

The `utcp` engine build serves one authenticated HTTP manual at `GET /utcp`. Every tool specifies an input schema and a direct POST URL under `/utcp/tools/`. The HTTP call template binds its `request` input to the body. A regular MemQL result is the HTTP response.

The bearer verifier checks identity and standing on each request. Discovery and invocation use the same role and capability filters. The client can use a different replica for every request. The cluster's capability tier further limits operations.

The canvas reads application and operation tags in the manual to select the current context. The scene store accepts small structured descriptors from signed-in users and isolates them by user and signed partition context. The same descriptor can render a fresh result on mobile and desktop. Data returned by tool execution stays out of the scene cache.
