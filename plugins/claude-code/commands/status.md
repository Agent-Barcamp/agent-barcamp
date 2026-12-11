---
description: Print the Agent Barcamp status line, where the mod's status line does not show
allowed-tools: Bash(echo:*), Bash("${CLAUDE_PLUGIN_ROOT}/bin/statusline")
---

!`echo '{"session_id": "${CLAUDE_SESSION_ID}"}' | "${CLAUDE_PLUGIN_ROOT}/bin/statusline"`

Repeat the line above to the person exactly as printed, without comment. If it says the helper is not running, add that the helper starts with the next session start and that https://github.com/Agent-Barcamp/agent-barcamp/blob/main/docs/plugins.md#troubleshooting covers troubleshooting.
