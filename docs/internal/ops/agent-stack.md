---
title: Agent Stack
audience: internal
status: stable
area: ops
sinceVersion: 0.15.0
owner: znas
---

# Development agent setup

Run `make setup-agents` to install the Superpowers plugin and CCPM skill. The setup script checks the installed marketplaces and plugins before changing them. Run `make verify-agents` to inspect their status. To update installed components, run `make setup-agents ARGS=--update`.

Use the GitHub CLI for repository operations. For cluster tools, connect to the MemQL tool manual using the [UTCP client instructions](../../public/operate/utcp-connect.md).
