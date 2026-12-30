# TwitchDropsMinerGo

English | [简体中文](README.zh-CN.md)

Mines Twitch Drops automatically, with campaign filtering, channel switching and claiming.

## Quick start

Download and extract a [release](https://github.com/INKCR0W/TwitchDropsMinerGo/releases), then run:

```sh
./miner-server
```

On Windows, run `miner-server.exe`. To run from source, use `go run ./cmd/miner-server`, which requires Go 1.26+.

The first time you start it in a terminal, follow the prompts: open the login link in your everyday browser, then paste the full address you land on after logging in back into the terminal. Your input is not displayed, and the login is saved automatically.

To switch accounts or renew an expired login, stop the service, run `./miner-server -login`, then start it again.

## Docker

```sh
mkdir tdm && cd tdm
curl -fLO https://raw.githubusercontent.com/INKCR0W/TwitchDropsMinerGo/main/deploy/compose.yaml
docker compose run --rm -it -e LANG=en miner -login
docker compose up -d
docker compose logs -f miner
```

The container has no system language, so it uses Chinese by default. `-e LANG=en` above only affects the login. To make the service use English too, set `language` to `en` in `runtime/settings.json`, which the login command creates, before running `docker compose up -d`. If the service is already running, run `docker compose restart miner` after the change.

Log times use the `TZ` value in `compose.yaml`, `Asia/Shanghai` by default. Change it to your own time zone before starting the service.

You can open the login link on your own computer or phone. To switch accounts or renew an expired login, run `docker compose stop miner` first, then repeat the login and start commands.

On Linux the container runs as root by default, so you need `sudo` to view or edit the settings and logs in `runtime/`. To edit them as a regular user:

1. Stop the container, then run `mkdir -p runtime && sudo chown -R "$(id -u):$(id -g)" runtime` in the directory that contains `compose.yaml`
2. Uncomment the `user` line in `compose.yaml` and replace the numbers with the output of `id -u` and `id -g`
3. Start it with `docker compose up -d`; `start` and `restart` do not apply changes made to `compose.yaml`

The default image tag is the stable release, `latest`. Use `edge` for the latest build of main. To update: `docker compose pull && docker compose up -d`. The container does not restart automatically by default.

## Configuration

The settings file `runtime/settings.json` is created automatically. Changes take effect after a restart; with Docker, use `docker compose restart miner`. If the file is malformed, the program reports where the problem is and exits without changing the file. By default only games in `priority` are mined, so **add your game names first**, or change `priority_mode`.

Most campaigns also require you to link your game account on Twitch's [Drops campaigns page](https://www.twitch.tv/drops/campaigns) first. When a game in `priority` has nothing to mine, the log explains why.

| Field | Description |
|---|---|
| `language` | Language of terminal prompts and logs: `en`, `zh-CN` or `auto`. The default, `auto`, follows the system: Chinese on Chinese systems and when no system language is detected, as in Docker containers; English otherwise |
| `priority` | Names of priority games, in order |
| `exclude` | Games to exclude |
| `priority_mode` | Which games to mine and in what order, see below |
| `enable_badges_emotes` | Whether to take part in badge and emote campaigns, `false` by default |
| `watch_stall_minutes` | Switch channels after this many minutes without progress, `10` by default, `0` to turn off |
| `proxy` | Proxy address, such as `http://127.0.0.1:7890` |

Values of `priority_mode`. The last three also mine games outside the priority list, after the ones on it:

- `priority_only`: only mine the priority list
- `ending_soonest`: campaigns that end soonest first
- `low_availability_first`: tightest schedule first (time remaining ÷ watch time still needed, smallest first)
- `smart_balance`: also orders the priority list by how tight the schedule is, and when there is time to spare, lets other games that are about to run out of time go first

Runtime data is stored in `runtime/`, mounted at `/data` in Docker. Use `-runtime-dir` to choose another directory. The login callback address and `state/cookies.json` contain credentials, so do not share them.

## Credits and license

The core protocol and scheduling logic are based on [DevilXD/TwitchDropsMiner](https://github.com/DevilXD/TwitchDropsMiner). This project is released under the [MIT License](LICENSE).

## Sponsor

TRON (TRX / TRC-20):

```text
TRyXHMLAmXUK6KQbxhTzr2wFtfc1nkCrow
```
