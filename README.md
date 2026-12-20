# CD211

[English](README_EN.md) | 简体中文

CD211 通过 aria2 RPC 接收磁力链接和种子，交给 **115 离线下载**，再由 CloudDrive2 将文件复制到 NAS。进度、重试和配置都在 Web 界面管理。

<p align="center">
  <img src="docs/assets/cd211-dashboard.png" alt="CD211 下载任务面板">
</p>

## 准备

- 已挂载 115 的 CloudDrive2，并启用 gRPC 访问。
- Docker。
- CloudDrive2、CD211 和需要读取下载文件的工具共用的 NAS 暂存目录，各容器内挂载到**相同路径**，例如 `/downloads`。

## 快速开始

### 1. 启动

```sh
docker run -d --name cd211 --restart unless-stopped -p 8080:8080 -e PUID=99 -e PGID=100 -v cd211_data:/data -v "$PWD/downloads:/downloads" turygo/cd211:latest
```

CloudDrive2 需使用同一 `PGID`，并以 `umask 0002` 启动，让各服务能管理暂存文件。

### 2. 完成设置

打开 `http://<cd211-host>:8080`，按向导设置 `admin` 密码、CloudDrive2 连接、115 下载目录和暂存目录。没有默认密码。

随后创建分类，例如电视剧用 `tv`、电影用 `movies`，为每个分类选择云端和暂存子目录。

### 3. 配置下载客户端

在 CD211 设置页生成 **aria2 RPC 密钥**。下载客户端选择 **Aria2**，主机和端口指向 CD211，默认端口为 `8080`。无需另装 aria2。

| 客户端 | 配置示例 |
|---|---|
| Sonarr | RPC Path 填 `/aria2/tv/rpc`，Secret Token 填密钥 |
| Radarr | RPC Path 填 `/aria2/movies/rpc`，Secret Token 填密钥 |
| AutoBangumi 3.3.6 | 地址填 `http://<cd211-host>:8080/aria2/bangumi`，密码填密钥；客户端自动追加 `/jsonrpc` |

将示例中的分类名换成已启用的分类。Sonarr 和 Radarr 的 Directory 留空。AutoBangumi 的下载目录应与对应分类的暂存目录一致。测试连接后保存。密钥可访问所有启用的分类，请仅在可信网络使用。

从 qBittorrent 接口升级前，备份数据库并暂停客户端。旧密钥失效，原生 API 令牌和 Webhook 保留。升级前已完成或失败的任务保留在 CD211 中，不再出现在 Sonarr 和 Radarr 的轮询列表里，避免重复导入和集中重搜。AutoBangumi 需按种子的 InfoHash 将旧任务关联到新 GID，并迁移番剧、去重和改名记录后再恢复自动整理。

新任务遇到 115 明确失败、确认超时或可执行文件时，CD211 返回 `error`，由 Sonarr 和 Radarr 按原设置决定是否重新搜索。挂载、连接和复制故障返回 `paused`，排障后在 CD211 重试。

[更新记录](CHANGELOG.md)
