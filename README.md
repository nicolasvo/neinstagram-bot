# instagram-bot

Telegram bot in Go: forward it an Instagram link (post, reel, carousel) and it
replies with the photos, videos and caption text.

## How it works

The bot long-polls Telegram, extracts `instagram.com` URLs from incoming
messages, and shells out to [gallery-dl](https://github.com/mikf/gallery-dl)
(with [yt-dlp](https://github.com/yt-dlp/yt-dlp) as a fallback for videos) to
download the media and metadata into a temp dir. Media is sent back as albums
of up to 10 items; the post caption goes on the first item, or as a separate
message if it exceeds Telegram's 1024-char caption limit.

## Setup

1. Install the downloaders: `brew install gallery-dl yt-dlp`
2. Create a bot with [@BotFather](https://t.me/BotFather) (`/newbot`) and copy
   the token.
3. Run:

```sh
TELEGRAM_BOT_TOKEN=123456:ABC... go run .
```

## Configuration (env vars)

| Variable | Purpose |
|---|---|
| `TELEGRAM_BOT_TOKEN` | Required. Token from BotFather. |
| `ALLOWED_USER_IDS` | Optional comma-separated Telegram user IDs. If set, everyone else is ignored. Get yours from [@userinfobot](https://t.me/userinfobot). |
| `INSTAGRAM_COOKIES_FILE` | Optional path to a Netscape-format `cookies.txt` exported from a logged-in Instagram session. |
| `COOKIES_FROM_BROWSER` | Optional browser name (`chrome`, `firefox`, `safari`) to read Instagram cookies from directly. |

## Instagram auth (read this when downloads fail)

Instagram aggressively rate-limits and login-walls anonymous requests, so
without cookies many posts — especially from a server IP — will fail with
"login required". Set `COOKIES_FROM_BROWSER=safari` (or export a `cookies.txt`
with a browser extension and use `INSTAGRAM_COOKIES_FILE`) to authenticate the
downloaders with your own session. Use a throwaway account if you're worried
about Instagram flagging automated access — this kind of scraping is against
their ToS, so keep it to personal use.

## Limits

- Telegram bots can upload files up to **50 MB**; longer videos will fail to send.
- Stories and highlights need cookies (they're login-gated).
