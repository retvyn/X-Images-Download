<div align="center">

# X-Images-Download

轻量 X (Twitter) 媒体解析下载 Telegram 机器人。

[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](./LICENSE) [![Go](https://img.shields.io/badge/Go-1.27-00ADD8.svg?logo=go)](./go.mod) [![Docker](https://img.shields.io/badge/Docker-debian%3Atrixie--slim-2496ED.svg?logo=docker)](./Dockerfile)

</div>

## 快速开始
1. 通过 `@BotFather` 获取 `TELEGRAM_BOT_TOKEN`，在部署目录创建 `.env` 与 `docker-compose.yml`：

```bash
printf 'TELEGRAM_BOT_TOKEN=your_bot_token_from_botfather\n' > .env
```

```yaml
services:
  x-images-download:
    image: ghcr.io/retvyn/x-images-download:latest
    container_name: x-images-download
    init: true
    restart: unless-stopped
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    pids_limit: 128
    env_file:
      - .env
    tmpfs:
      - /tmp:rw,noexec,nosuid,nodev,size=256m,mode=1777
```

2. 拉取镜像并启动：

```bash
docker compose pull && docker compose up -d
```

## 使用方式
私聊机器人直接发送 X (Twitter) 推文或媒体链接，或使用 `/start`、`/help`、`/dl <链接>`。

## 环境变量
| 变量 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `TELEGRAM_BOT_TOKEN` | *（空）* | 必填，通过 `@BotFather` 获取 |
| `ALLOWED_USER_IDS` | *（空）* | 可选，留空允许全部用户，逗号分隔 Telegram 数字 User ID |
| `DOWNLOAD_TIMEOUT_SECONDS` | `60` | 单文件下载超时秒数 |
| `MAX_URLS_PER_MESSAGE` | `5` | 单条消息最多解析链接数 |
| `MAX_CONCURRENT_JOBS` | `8` | 最大并发处理任务数 |
| `LOG_LEVEL` | `OFF` | 默认 `OFF` 关闭日志；可选 `OFF` / `DEBUG` / `INFO` / `WARN` / `ERROR` |
| `EXTRACTOR_PROVIDERS` | `fxtwitter,vxtwitter,syndication` | 可选，逗号分隔的解析上游顺序与开关 |

## 开源协议
本项目基于 [MIT License](./LICENSE) 开源。
