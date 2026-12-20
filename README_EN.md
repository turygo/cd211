# CD211

English | [简体中文](README.md)

CD211 accepts torrents and magnets over aria2 RPC, uses **115 offline downloads**, and asks CloudDrive2 to copy the results to your NAS. Manage progress, retries, and settings in the Web UI.

<p align="center">
  <img src="docs/assets/cd211-dashboard.png" alt="CD211 download dashboard">
</p>

## Prerequisites

- CloudDrive2 with 115 mounted and gRPC access enabled.
- Docker.
- One NAS staging directory shared by CloudDrive2, CD211, and tools that need to read the downloaded files, mounted at the **same path** in each container, such as `/downloads`.

## Quick start

### 1. Start CD211

```sh
docker run -d --name cd211 --restart unless-stopped -p 8080:8080 -e PUID=99 -e PGID=100 -v cd211_data:/data -v "$PWD/downloads:/downloads" turygo/cd211:latest
```

CloudDrive2 must use the same `PGID` and start with `umask 0002` so all services can manage the staging files.

### 2. Complete setup

Open `http://<cd211-host>:8080` and follow the wizard to set the `admin` password, CloudDrive2 connection, 115 download directory, and staging directory. There is no default password.

Then create categories, such as `tv` for series and `movies` for films, and choose cloud and staging subdirectories for each.

### 3. Configure your download client

Generate an **aria2 RPC secret** in CD211 Settings. Select **Aria2** and point the client at CD211 (default port `8080`). No separate aria2 installation is required.

| Client | Example |
|---|---|
| Sonarr | RPC Path `/aria2/tv/rpc`, Secret Token set to the secret |
| Radarr | RPC Path `/aria2/movies/rpc`, Secret Token set to the secret |
| AutoBangumi 3.3.6 | Host `http://<cd211-host>:8080/aria2/bangumi`, password set to the secret. The client appends `/jsonrpc`. |

Use enabled category names. Leave Directory blank in Sonarr and Radarr. Set AutoBangumi's download path to the category staging directory. Test and save. The secret covers all enabled categories. Use a trusted network.

Before upgrading from the qBittorrent interface, back up SQLite and pause the clients. Old download keys are revoked. Native tokens and webhooks are retained. CD211 keeps previously completed and failed tasks out of Sonarr and Radarr polling lists to prevent repeated imports and searches. Before resuming AutoBangumi, match old tasks to GIDs by info hash and migrate series, deduplication and rename records.

New explicit 115 failures, confirmed offline timeouts and executable payloads report `error`. Sonarr and Radarr decide whether to search again. Mount, connection and copy failures report `paused`; resolve the underlying issue and retry in CD211.

[Changelog](CHANGELOG.md)
