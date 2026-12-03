---
title: Connect a UTCP client
audience: public
status: stable
area: operate
sinceVersion: 0.33.0
owner: znas
---

# Connect a UTCP client

On the local cluster, sign in to MemQL and supply a valid MemQL bearer to the HTTP plugin. The provider manual is available at `https://utcp.memql.localhost/utcp`. The browser canvas also exposes the manual through its own origin.

```sh
curl --fail-with-body -H "Authorization: Bearer ${MEMQL_TOKEN}" \
    https://utcp.memql.localhost/utcp
```

The manual declares UTCP 1.1.0, a manual version, and an array of tools. Inspect each tool's name, description, inputs, outputs, and HTTP call template. The catalog reflects the calling identity, deployment tier, and application grants. A new discovery after permissions change can return a different catalog.

Supply the tool's arguments as the `request` field when invoking through a UTCP client. The HTTP template uses that field as the entire JSON body. When calling the HTTP endpoint directly, send the inner object. The server validates the arguments, resolves the caller again, and returns the operation's JSON value. HTTP 401 requires an authenticated bearer. A tool unavailable to the caller returns an error.

The default listener is port 8090. Set `MEMQL_UTCP_PUBLIC_URL` to the externally reachable base origin when overriding the cluster domain. Configure `MEMQL_UTCP_MODE` to choose the deployment capability tier and `MEMQL_UTCP_TOOL_TIMEOUT` to bound tool execution.
