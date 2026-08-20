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
| `INSTAGRAM_COOKIES_FILE` | Optional path to a Netscape-format `cookies.txt` exported from a logged-in session. Despite the name it's passed to both downloaders for every site, so one file can carry Instagram and TikTok cookies together. |
| `COOKIES_FROM_BROWSER` | Optional browser name (`chrome`, `firefox`, `safari`) to read cookies from directly — again for all sites, not just Instagram. |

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

## Limits

- Telegram bots can upload files up to **50 MB**; longer videos will fail to send.
- Stories and highlights need cookies (they're login-gated).
- TikTok account links (`tiktok.com/@user`) are rejected on purpose — send a
  single video, otherwise yt-dlp would start pulling the whole account.
- TikTok downloads depend on tikwm.com being up (unless you configure cookies).
  It's an unofficial third-party service and could rate-limit or disappear.
