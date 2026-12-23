# Plugin v2 permissions

Risk tier: **Standard**. No direct database access. `plugin.json` holds the full list.

- The plugin uses no hook that receives messages, users or channels, so it needs no `posts:read`.
- It stores metrics in a local directory, not through the Mattermost file API, so it needs no `files:write_prefix`. Adding that scope would make the plugin Elevated.
- `ConfigurationWillBeSaved` is not declared because it would make the plugin Privileged. Settings are therefore not validated before they are saved.
