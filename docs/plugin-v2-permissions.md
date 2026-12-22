# Plugin v2 permissions

Risk tier: **Elevated**. No direct database access. `plugin.json` holds the full list; this page explains the entries that raise the tier or are not obvious.

| Entry | Why |
| --- | --- |
| `files:write_prefix` (Elevated) | Reserved for storing metrics blocks and dumps in the Mattermost file store. The plugin does not call it yet: it writes to a local directory. Without it the plugin would be Standard. |
| `allowed_filestore_prefixes` | Limited to `plugins/com.mattermost.mattermost-plugin-metrics/`. Any other prefix makes the plugin Privileged. |

The plugin uses no message hook and does not need `posts:read`. `ConfigurationWillBeSaved` is not declared because it would make the plugin Privileged; settings are therefore not validated before they are saved.
