# Plugin v2 permissions

Risk tier: **Privileged**, because of `core_metrics`. The server must allow Privileged plugins (`AllowPrivilegedPlugins`). No direct database access. `plugin.json` holds the full list.

- `core_metrics` lets the plugin reach the metrics port of every Core pod. It is the only entry above Standard.
- The plugin uses no hook that receives messages, users or channels, so it needs no `posts:read`.
- It stores metrics in a local directory, not through the Mattermost file API, so it needs no `files:write_prefix`.
- `ConfigurationWillBeSaved` is not declared, because it needs another Privileged approval. Settings are therefore not validated before they are saved.

## Running as a pod

- **Scraping:** the plugin scrapes port 8067 on every Core pod, which it finds through the DNS name of the Core gateway Service. `core_metrics` makes the Operator allow that egress.
- **Storage:** metrics and dumps are stored in `MM_PLUGIN_LOCAL_FILESTORE_DIR`, by default a directory in `/tmp`. They are lost when the pod is replaced unless that directory is on a persistent volume. Run one replica.
