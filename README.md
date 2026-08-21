# instagram-bot

Telegram bot in Go: forward it an Instagram link (post, reel, carousel) or a
TikTok link and it replies with the photos, videos and caption text.

## How it works

The bot long-polls Telegram, extracts `instagram.com` and `tiktok.com` URLs
from incoming messages, and shells out to
[gallery-dl](https://github.com/mikf/gallery-dl)
(with [yt-dlp](https://github.com/yt-dlp/yt-dlp) as a fallback for videos) to
download the media and metadata into a temp dir. Media is sent back as albums
of up to 10 items; the post caption goes on the first item, or as a separate
message if it exceeds Telegram's 1024-char caption limit.

TikTok takes a different route. TikTok login-walls anonymous access to its own
API — even for public videos — so yt-dlp can only fetch them with a logged-in
`sessionid` cookie. Instead, TikTok links (including the `vm.`/`vt.` short
redirects) are resolved through [tikwm](https://www.tikwm.com)'s public API,
which returns plain CDN URLs the bot then fetches itself, so `MEDIA_PROXY`
still applies. Photo-mode (slideshow) posts come back as a gallery.

**This means every TikTok link you send is also sent to tikwm.com.** If you'd
rather not use a third party, configure cookies for a TikTok-logged-in session
(below) — the bot then prefers yt-dlp and only falls back to tikwm if that
fails.

An Instagram *profile* link (`instagram.com/<user>`) is answered with the
account's avatar, name and bio, plus a button that fetches its latest non-reel
post. That lookup doesn't use the downloaders: the bot asks Instagram's
`web_profile_info` API itself, sending the headers and self-issued `csrftoken`
the logged-out web app uses. Instagram soft-blocks anonymous API callers by IP
(HTTP 401 even for public accounts), so it retries on `i.instagram.com` and
then falls back to scraping the profile page's inline JSON, which carries the
same fields and is served more freely. Cookies from `INSTAGRAM_COOKIES_FILE`
are sent with all three attempts; when every one is refused the bot says so and
points at the cookie settings.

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
| `INSTAGRAM_COOKIES_FILE` | Optional path to a Netscape-format `cookies.txt` exported from a logged-in session. Despite the name it's passed to both downloaders for every site, so one file can carry Instagram and TikTok cookies together. The bot also reads the file itself, so its Instagram cookies authenticate profile lookups. |
| `COOKIES_FROM_BROWSER` | Optional browser name (`chrome`, `firefox`, `safari`) to read cookies from directly — again for all sites, not just Instagram. Only the downloaders can use it; profile lookups need `INSTAGRAM_COOKIES_FILE`. |
| `TELEGRAM_API_ROOT` | Optional base URL of a local Bot API server (e.g. `http://telegram-bot-api:8081`). Unset means the cloud API. Under docker compose this is set for you — see below. |
| `TELEGRAM_API_ID` / `TELEGRAM_API_HASH` | Telegram *application* credentials from [my.telegram.org/apps](https://my.telegram.org/apps), used only by the local Bot API server. Not the bot token. |
| `COMPOSE_PROFILES` | Read by docker compose, not the bot. Set to `local-api` to start the local Bot API server alongside it. |

## Instagram and TikTok auth (read this when downloads fail)

Instagram aggressively rate-limits and login-walls anonymous requests, so
without cookies many posts — especially from a server IP — will fail with
"login required". Set `COOKIES_FROM_BROWSER=safari` (or export a `cookies.txt`
with a browser extension and use `INSTAGRAM_COOKIES_FILE`) to authenticate the
downloaders with your own session. Use a throwaway account if you're worried
about Instagram flagging automated access — this kind of scraping is against
their ToS, so keep it to personal use.

TikTok is stricter still, but cookies are **optional** there because of the
tikwm fallback described above. yt-dlp answers anonymous TikTok requests with
"TikTok is requiring login for access to this content", and none of these get
around it (all verified against a public video on 2026-08-21):

- upgrading yt-dlp to the current release (2026.8.19)
- the `api_hostname`, `app_info` and `impersonate` extractor args
- anonymous device cookies (`ttwid`, `msToken`) exported from a browser
- the `/embed/v2/` page (client-rendered, carries no media URL)
- the unsigned mobile API (`aweme/v1/feed`), which answers `429 ratelimit`

Only a real logged-in `sessionid` works. Set one up if you want to avoid
tikwm; otherwise TikTok works out of the box with no cookies at all.

## Raising the 50 MB cap (local Bot API server)

The cloud Bot API refuses bot uploads over 50 MB with "Request Entity Too
Large", which rules out longer videos. Running your own
[Bot API server](https://github.com/tdlib/telegram-bot-api) with `--local`
raises the ceiling to 2000 MB. It ships as an optional compose profile.

1. Get an `api_id` / `api_hash` from
   [my.telegram.org/apps](https://my.telegram.org/apps). These are Telegram
   **application** credentials tied to your phone number — not the bot token.
2. Put them in `.env`, and switch the profile on:

   ```sh
   TELEGRAM_API_ID=1234567
   TELEGRAM_API_HASH=0123456789abcdef0123456789abcdef
   COMPOSE_PROFILES=local-api
   ```

3. **Log the bot out of the cloud API** — this step is mandatory. Until you
   do, there is no guarantee the bot receives updates from a local server:

   ```sh
   curl "https://api.telegram.org/bot<YOUR_TOKEN>/logOut"
   ```

   Note this is one-way for a while: you can log in on the local server
   immediately, but **cannot return to the cloud API for 10 minutes**. Use
   `logOut` only when migrating — for ordinary restarts it isn't needed.

4. `docker compose up -d --build`

The bot detects the server through `TELEGRAM_API_ROOT` (compose sets it
automatically whenever `TELEGRAM_API_ID` is present), raises its internal
limit to 2000 MB, and logs `using local Bot API server`. It retries the
connection for a minute at startup, since the server needs a few seconds to
initialise.

To go back to the cloud API, clear `COMPOSE_PROFILES` and `TELEGRAM_API_ID` in
`.env` and recreate — the bot falls back to the 50 MB ceiling on its own.

The image used is the community build
[`aiogram/telegram-bot-api`](https://github.com/aiogram/telegram-bot-api);
the upstream project publishes no official image.

## Limits

- Telegram bots can upload files up to **50 MB** on the cloud API, or
  **2000 MB** with the local Bot API server described above. Over the limit
  the bot reports the size instead of failing with a raw "Request Entity Too
  Large". For TikTok this is caught before downloading (tikwm reports each
  render's size up front) and the smaller render is preferred when the HD one
  wouldn't fit. In a mixed album, oversized items are skipped and the rest go
  through.
- Stories and highlights need cookies (they're login-gated).
- Profile lookups can also be refused outright (HTTP 401) when Instagram has
  soft-blocked the exit IP. Cookies, or `MEDIA_PROXY` pointed at a residential
  IP, are the fixes.
- TikTok account links (`tiktok.com/@user`) are rejected on purpose — send a
  single video, otherwise yt-dlp would start pulling the whole account.
- TikTok downloads depend on tikwm.com being up (unless you configure cookies).
  It's an unofficial third-party service and could rate-limit or disappear.
