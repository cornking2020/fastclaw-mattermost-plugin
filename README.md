# FastClaw Mattermost Plugin

A [FastClaw](https://github.com/fastclaw-ai/fastclaw) channel plugin that connects your AI agents to a [Mattermost](https://mattermost.com)
server.

## How it works

FastClaw spawns this plugin as a subprocess and communicates over **JSON-RPC 2.0 via stdin/stdout**.

- Incoming Mattermost messages → plugin sends `message.inbound` notification to FastClaw
- FastClaw agent replies → plugin receives `channel.send` RPC → posts message via Mattermost REST API
- Reconnects automatically if the WebSocket drops

## Requirements

- Go 1.23+ (to build from source)
- A running Mattermost server (v7+)
- A Mattermost bot account with a personal access token

## Installation

### 1. Create a Mattermost bot account

In Mattermost: **System Console → Integrations → Bot Accounts → Add Bot Account**

Or via the API:

```sh
curl -X POST https://your-mattermost/api/v4/bots \
  -H "Authorization: Bearer <admin-token>" \
  -H "Content-Type: application/json" \
  -d '{"username": "my-bot", "display_name": "AI Bot"}'
```

Then create a personal access token for the bot: **System Console → User Management → Users → [bot] → Personal Access Tokens → Create**.

### 2. Build the plugin binary

```sh
git clone https://github.com/your-username/fastclaw-mattermost-plugin
cd fastclaw-mattermost-plugin
go build -o mattermost-plugin .
```

### 3. Install into FastClaw

Copy the plugin directory to your FastClaw plugins path (default: `~/.fastclaw/plugins/`):

```sh
mkdir -p ~/.fastclaw/plugins/mattermost
cp mattermost-plugin ~/.fastclaw/plugins/mattermost/
cp plugin.json      ~/.fastclaw/plugins/mattermost/
```

### 4. Configure FastClaw

Add the plugin to your `~/.fastclaw/fastclaw.json`:

```json
{
  "plugins": {
    "enabled": true,
    "entries": {
      "mattermost": {
        "enabled": true,
        "config": {
          "serverUrl": "http://localhost:8065",
          "token": "your-bot-personal-access-token",
          "channelId": ""
        }
      }
    }
  },
  "bindings": [
    {
      "agentId": "your-agent-id",
      "match": {
        "channel": "mattermost"
      }
    }
  ],
  "teams": {
    "default": {
      "agents": [
        "your-agent-id"
      ],
      "defaultAgent": "your-agent-id",
      "groupBehavior": "default-agent"
    }
  }
}
```

## Configuration options

| Field       | Required | Description                                                                                            |
|-------------|----------|--------------------------------------------------------------------------------------------------------|
| `serverUrl` | yes      | Mattermost server base URL, e.g. `http://localhost:8065`                                               |
| `token`     | yes      | Bot personal access token                                                                              |
| `channelId` | no       | Restrict the bot to a single channel ID. Leave empty to listen to all channels the bot is a member of. |

## Docker

If you run FastClaw in Docker, build the plugin binary into your image:

```dockerfile
FROM golang:alpine AS plugin-builder
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /mattermost-plugin .

FROM your-fastclaw-image
COPY --from=plugin-builder /mattermost-plugin /opt/fastclaw-plugins/mattermost/mattermost-plugin
COPY plugin.json                               /opt/fastclaw-plugins/mattermost/plugin.json
```

Then set the plugin path in `fastclaw.json`:

```json
{
  "plugins": {
    "enabled": true,
    "paths": [
      "/opt/fastclaw-plugins"
    ]
  }
}
```

## Notes

- The bot must be **invited to a channel** before it can receive messages from it
- `groupBehavior: "default-agent"` in the teams config makes the bot respond to every message. Without it, the bot only responds when
  directly `@mentioned`
- All messages (both channel posts and DMs) are routed through FastClaw's DM handler, so the agent replies to every message unconditionally

## License

MIT
