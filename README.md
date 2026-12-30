# TwitchDropsMinerGo

简体中文 | [English](README.en.md)

Twitch Drops 自动挂机，支持活动筛选、自动切台和领取。

## 快速开始

下载并解压[发布包](https://github.com/INKCR0W/TwitchDropsMinerGo/releases)，运行：

```sh
./miner-server
```

Windows 运行 `miner-server.exe`。源码运行使用 `go run ./cmd/miner-server`，需要 Go 1.26+。

首次在终端启动，按提示用日常浏览器打开登录链接，再将登录后的完整地址粘贴回终端。输入不会回显，登录成功后自动保存。

换账号或登录失效时先停止服务，运行 `./miner-server -login`，再重新启动。

## Docker 部署

```sh
mkdir tdm && cd tdm
curl -fLO https://raw.githubusercontent.com/INKCR0W/TwitchDropsMinerGo/main/deploy/compose.yaml
docker compose run --rm -it miner -login
docker compose up -d
docker compose logs -f miner
```

登录链接可在自己的电脑或手机上打开。换账号或登录失效时先执行 `docker compose stop miner`，再重复登录和启动命令。

Linux 上容器默认以 root 运行，`runtime/` 里的配置和日志要用 `sudo` 查看、编辑。想用普通用户编辑：

1. 停止容器，在 `compose.yaml` 所在目录执行 `mkdir -p runtime && sudo chown -R "$(id -u):$(id -g)" runtime`
2. 取消 `compose.yaml` 里 `user` 一行的注释，换成 `id -u` 和 `id -g` 输出的数字
3. 用 `docker compose up -d` 启动；改过 `compose.yaml` 后用 `start` 或 `restart` 启动不会生效

镜像默认使用正式版 `latest`，main 最新构建使用 `edge`。更新：`docker compose pull && docker compose up -d`。容器默认不自动重启。

## 配置

配置文件 `runtime/settings.json` 自动生成，修改后重启生效，Docker 用 `docker compose restart miner`；格式写错时程序会指出位置并退出，不改动该文件。默认只挂 `priority` 中的游戏，**需要先填入游戏名**，或修改 `priority_mode`。

大多数活动还需要先在 Twitch 的[掉宝活动页](https://www.twitch.tv/drops/campaigns)关联对应的游戏账号。`priority` 中的游戏没有可挂的活动时，日志会说明原因。

| 字段 | 说明 |
|---|---|
| `language` | 终端提示和日志的语言：`zh-CN`、`en` 或 `auto`，默认 `auto`，跟随系统：中文系统和检测不到语言时（如 Docker 容器）用中文，其他用英文 |
| `priority` | 优先游戏名，按列表排序 |
| `exclude` | 排除的游戏 |
| `priority_mode` | 挂哪些游戏、按什么顺序，见下方 |
| `enable_badges_emotes` | 是否参与徽章、表情活动，默认 `false` |
| `watch_stall_minutes` | 连续多少分钟没有进度就换频道，默认 `10`，`0` 表示关闭 |
| `proxy` | 代理地址，如 `http://127.0.0.1:7890` |

`priority_mode` 的取值，后三种也会挂优先列表以外的游戏，优先列表在前：

- `priority_only`：只挂优先列表
- `ending_soonest`：先结束的优先
- `low_availability_first`：时间最紧的优先（剩余时间 ÷ 还需观看时长，越小越先）
- `smart_balance`：优先列表内部也按时间紧张程度排，时间充裕时让快来不及的其他游戏插队

运行数据保存在 `runtime/`，Docker 中挂载到 `/data`。可用 `-runtime-dir` 更换目录。登录回调地址和 `state/cookies.json` 含凭据，请勿公开。

## 致谢与许可证

核心协议和调度逻辑参考 [DevilXD/TwitchDropsMiner](https://github.com/DevilXD/TwitchDropsMiner)。本项目使用 [MIT 许可证](LICENSE)。

## 赞助

TRON（TRX / TRC-20）：

```text
TRyXHMLAmXUK6KQbxhTzr2wFtfc1nkCrow
```
