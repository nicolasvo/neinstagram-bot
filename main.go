package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

// httpClient fetches media from Instagram's CDN. configureProxy points it
// (and the downloader subprocesses, via proxyArgs) at MEDIA_PROXY so all
// Instagram traffic can exit through a residential IP; Telegram API traffic
// intentionally stays direct.
var httpClient = &http.Client{Timeout: 60 * time.Second}

func configureProxy() {
	p := os.Getenv("MEDIA_PROXY")
	if p == "" {
		return
	}
	u, err := url.Parse(p)
	if err != nil {
		log.Fatalf("invalid MEDIA_PROXY %q: %v", p, err)
	}
	httpClient.Transport = &http.Transport{Proxy: http.ProxyURL(u)}
}

// apiEndpoint returns the Bot API endpoint template. TELEGRAM_API_ROOT points
// at a self-hosted local Bot API server (e.g. http://telegram-bot-api:8081),
// which raises the upload limit from 50 MB to 2000 MB; unset means the cloud
// API. Telegram traffic deliberately ignores MEDIA_PROXY either way.
func apiEndpoint() string {
	root := strings.TrimRight(os.Getenv("TELEGRAM_API_ROOT"), "/")
	if root == "" {
		return tgbotapi.APIEndpoint
	}
	return root + "/bot%s/%s"
}

// dialTelegram connects to the Bot API, retrying for a minute. A local Bot
// API server needs a few seconds to initialise, and compose starts us
// alongside it, so the first attempts can legitimately fail.
func dialTelegram(token, endpoint string) (*tgbotapi.BotAPI, error) {
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		var bot *tgbotapi.BotAPI
		if bot, err = tgbotapi.NewBotAPIWithAPIEndpoint(token, endpoint); err == nil {
			return bot, nil
		}
		if endpoint == tgbotapi.APIEndpoint {
			return nil, err // cloud API is always up; don't mask a bad token
		}
		log.Printf("waiting for Bot API server: %v", err)
		time.Sleep(3 * time.Second)
	}
	return nil, err
}

// proxyArgs passes MEDIA_PROXY to yt-dlp and gallery-dl, which share the
// same --proxy flag.
func proxyArgs() []string {
	if p := os.Getenv("MEDIA_PROXY"); p != "" {
		return []string{"--proxy", p}
	}
	return nil
}

var supportedURL = regexp.MustCompile(`https?://(?:(?:www\.|mobile\.)?(?:instagram\.com|x\.com|twitter\.com)|(?:www\.|vm\.|vt\.|m\.)?tiktok\.com)/\S+`)

// Twitter/X links aren't downloaded — they're rewritten to xfixup.com
// (FixTweet), whose embed lets Telegram render the video/images inline.
var twitterHost = regexp.MustCompile(`(?i)^(https?://)(?:www\.|mobile\.)?(?:x\.com|twitter\.com)/`)

// TikTok links, including the vm./vt. short redirects yt-dlp resolves itself.
var tiktokHost = regexp.MustCompile(`(?i)^https?://(?:[a-z0-9-]+\.)?tiktok\.com/`)

var (
	photoExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}
	videoExts = map[string]bool{".mp4": true, ".mov": true, ".webm": true, ".mkv": true}
)

const captionLimit = 1024

// telegramUploadLimit is the ceiling for bot uploads; going over it fails the
// send with "Request Entity Too Large". The cloud Bot API caps it at 50 MB,
// but a self-hosted local server (TELEGRAM_API_ROOT) raises it to 2000 MB —
// main() bumps this at startup when one is configured.
var telegramUploadLimit int64 = 50 << 20

const localUploadLimit int64 = 2000 << 20

func uploadLimitMB() int64 { return telegramUploadLimit >> 20 }

// errTooLarge marks media that exceeds telegramUploadLimit. It's a dead end,
// not a download failure, so download() returns it instead of falling through
// to another downloader that would fetch the same oversized file.
var errTooLarge = errors.New("over the Telegram upload limit")

// Instagram's CDN and API reject non-browser user agents from some networks.
const browserUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0 Safari/537.36"

func main() {
	configureProxy()

	// Resolved before the debug branch so `instagram-bot <url>` enforces the
	// same size ceiling the running bot would.
	endpoint := apiEndpoint()
	if endpoint != tgbotapi.APIEndpoint {
		telegramUploadLimit = localUploadLimit
	}

	// Debug mode: `instagram-bot <url>` runs the download step only and
	// reports what would be sent, without touching Telegram.
	if len(os.Args) > 1 {
		dir, err := os.MkdirTemp("", "igbot-test-*")
		if err != nil {
			log.Fatal(err)
		}
		defer os.RemoveAll(dir)
		files, caption, missing, err := download(dir, os.Args[1])
		if err != nil {
			log.Fatalf("download failed: %v", err)
		}
		for _, f := range files {
			fmt.Println(f)
		}
		if missing > 0 {
			fmt.Printf("missing: %d\n", missing)
		}
		fmt.Printf("caption: %.120s\n", caption)
		return
	}

	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN is not set")
	}

	if endpoint != tgbotapi.APIEndpoint {
		log.Printf("using local Bot API server at %s (upload limit %d MB)",
			os.Getenv("TELEGRAM_API_ROOT"), uploadLimitMB())
	}

	bot, err := dialTelegram(token, endpoint)
	if err != nil {
		log.Fatalf("telegram auth failed: %v", err)
	}
	log.Printf("authorized as @%s", bot.Self.UserName)

	allowed := parseAllowedUsers(os.Getenv("ALLOWED_USER_IDS"))

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 30
	for update := range bot.GetUpdatesChan(u) {
		if cq := update.CallbackQuery; cq != nil {
			bot.Request(tgbotapi.NewCallback(cq.ID, ""))
			if len(allowed) > 0 && !allowed[cq.From.ID] {
				continue
			}
			username, ok := strings.CutPrefix(cq.Data, "posts:")
			if !ok || cq.Message == nil {
				continue
			}
			go func(chatID int64, username string) {
				if err := handleLastPost(bot, chatID, username); err != nil {
					log.Printf("last post @%s: %v", username, err)
					reply(bot, chatID, fmt.Sprintf("Couldn't fetch the last post of @%s\n%v", username, err))
				}
			}(cq.Message.Chat.ID, username)
			continue
		}

		msg := update.Message
		if msg == nil {
			continue
		}
		if len(allowed) > 0 && !allowed[msg.From.ID] {
			continue
		}

		text := strings.TrimSpace(msg.Text + " " + msg.Caption)
		urls := findSupportedURLs(text)
		if len(urls) == 0 {
			reply(bot, msg.Chat.ID, "Send or forward me an Instagram, TikTok or X/Twitter post link and I'll return its photos, videos and caption.")
			continue
		}

		go func(chatID int64, urls []string) {
			for _, url := range urls {
				if twitterHost.MatchString(url) {
					reply(bot, chatID, twitterHost.ReplaceAllString(url, "${1}xfixup.com/"))
					continue
				}
				if tiktokProfile(url) {
					reply(bot, chatID, "That's a TikTok profile — send me a link to a single video.")
					continue
				}
				if user := instagramProfileUser(url); user != "" {
					if err := handleProfile(bot, chatID, user); err != nil {
						log.Printf("profile %s: %v", user, err)
						reply(bot, chatID, fmt.Sprintf("Couldn't fetch profile @%s\n%v", user, err))
					}
					continue
				}
				if err := handleURL(bot, chatID, url); err != nil {
					log.Printf("failed %s: %v", url, err)
					reply(bot, chatID, fmt.Sprintf("Couldn't fetch %s\n%v", url, err))
				}
			}
		}(msg.Chat.ID, urls)
	}
}

func findSupportedURLs(text string) []string {
	urls := supportedURL.FindAllString(text, -1)
	for i, u := range urls {
		urls[i] = cleanURL(strings.TrimRight(u, ").,>"))
	}
	return urls
}

// cleanURL strips the query string and fragment — for Instagram and X post
// links these only carry tracking parameters (igsh, utm_*, s, t), never
// anything needed to identify the post.
func cleanURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func parseAllowedUsers(s string) map[int64]bool {
	allowed := map[int64]bool{}
	for _, part := range strings.Split(s, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
			allowed[id] = true
		}
	}
	return allowed
}

// keepChatAction keeps a chat-action status visible in the chat
// (Telegram expires chat actions after ~5s) until the returned stop func is
// called — same pattern as speech-to-text-bot's keep_typing.
func keepChatAction(bot *tgbotapi.BotAPI, chatID int64, action string) (stop func()) {
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()
		for {
			bot.Send(tgbotapi.NewChatAction(chatID, action))
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(done) }
}

// instagramProfileUser returns the username when the link is a profile page
// (instagram.com/<user>) rather than content, else "".
func instagramProfileUser(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || !strings.HasSuffix(strings.ToLower(u.Hostname()), "instagram.com") {
		return ""
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	// Anything deeper than instagram.com/<user> is content (p/reel/tv/...),
	// and top-level app pages aren't profiles.
	if len(segs) != 1 || segs[0] == "" {
		return ""
	}
	switch strings.ToLower(segs[0]) {
	case "p", "reel", "reels", "tv", "stories", "share", "explore", "accounts":
		return ""
	}
	return segs[0]
}

// tiktokProfile reports whether a TikTok link is an account page
// (tiktok.com/@user) rather than a single video — yt-dlp would otherwise
// happily start downloading the account's entire catalogue.
func tiktokProfile(raw string) bool {
	if !tiktokHost.MatchString(raw) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	return len(segs) == 1 && strings.HasPrefix(segs[0], "@")
}

type igUser struct {
	Username      string `json:"username"`
	FullName      string `json:"full_name"`
	Biography     string `json:"biography"`
	ProfilePicURL string `json:"profile_pic_url_hd"`
	Timeline      struct {
		Edges []struct {
			Node struct {
				Shortcode string `json:"shortcode"`
				IsVideo   bool   `json:"is_video"`
			} `json:"node"`
		} `json:"edges"`
	} `json:"edge_owner_to_timeline_media"`
}

// fetchProfile queries Instagram's web_profile_info endpoint — one of the
// few still served anonymously (requires the web app's X-IG-App-ID header).
// The response also carries the account's ~12 most recent posts.
func fetchProfile(username string) (igUser, error) {
	var user igUser
	req, err := http.NewRequest("GET",
		"https://i.instagram.com/api/v1/users/web_profile_info/?username="+url.QueryEscape(username), nil)
	if err != nil {
		return user, err
	}
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("X-IG-App-ID", "936619743392459")
	resp, err := httpClient.Do(req)
	if err != nil {
		return user, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return user, fmt.Errorf("profile lookup failed: HTTP %d", resp.StatusCode)
	}
	var payload struct {
		Data struct {
			User igUser `json:"user"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return user, fmt.Errorf("profile lookup: %w", err)
	}
	if payload.Data.User.Username == "" {
		return user, fmt.Errorf("no such account: @%s", username)
	}
	return payload.Data.User, nil
}

// handleProfile replies with the account's profile photo, name and bio, plus
// an inline button that expands into the account's last posts.
func handleProfile(bot *tgbotapi.BotAPI, chatID int64, username string) error {
	stop := keepChatAction(bot, chatID, "upload_document")
	defer stop()

	user, err := fetchProfile(username)
	if err != nil {
		return err
	}

	caption := strings.TrimSpace(fmt.Sprintf("%s (@%s)\n\n%s", user.FullName, user.Username, user.Biography))
	keyboard := tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
		tgbotapi.NewInlineKeyboardButtonData("Show last post", "posts:"+user.Username),
	))

	sendText := func() error {
		m := tgbotapi.NewMessage(chatID, caption)
		m.ReplyMarkup = keyboard
		_, err := bot.Send(m)
		return err
	}
	if user.ProfilePicURL == "" {
		return sendText()
	}

	dir, err := os.MkdirTemp("", "igbot-profile-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pic := filepath.Join(dir, username+".jpg")
	if err := downloadFile(user.ProfilePicURL, pic); err != nil {
		return sendText() // still deliver the text
	}
	p := tgbotapi.NewPhoto(chatID, tgbotapi.FilePath(pic))
	p.Caption = caption
	p.ReplyMarkup = keyboard
	_, err = bot.Send(p)
	return err
}

// handleLastPost sends the account's most recent post — skipping reels —
// through the regular media pipeline.
func handleLastPost(bot *tgbotapi.BotAPI, chatID int64, username string) error {
	user, err := fetchProfile(username)
	if err != nil {
		return err
	}
	for _, edge := range user.Timeline.Edges {
		if edge.Node.IsVideo {
			continue
		}
		return handleURL(bot, chatID, "https://www.instagram.com/p/"+edge.Node.Shortcode+"/")
	}
	return fmt.Errorf("@%s has no recent non-reel posts", username)
}

func handleURL(bot *tgbotapi.BotAPI, chatID int64, url string) error {
	// "upload_document" shows as "sending a file…" — the most media-neutral
	// of Telegram's chat actions (there's no generic "sending media").
	stop := keepChatAction(bot, chatID, "upload_document")
	defer stop()

	dir, err := os.MkdirTemp("", "igbot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	files, caption, missing, err := download(dir, url)
	if err != nil {
		return err
	}
	if len(files) == 0 && caption == "" {
		return fmt.Errorf("no media found (post may be private or login-walled — see cookies setup in README)")
	}
	if missing > 0 {
		reply(bot, chatID, fmt.Sprintf("⚠️ %d media item(s) couldn't be downloaded", missing))
	}
	// Telegram rejects oversized uploads with "Request Entity Too Large",
	// which fails the whole album — drop those and send the rest.
	files, tooBig := splitOversized(files)
	for _, mb := range tooBig {
		reply(bot, chatID, fmt.Sprintf("⚠️ Skipped a %.0f MB file — over the %d MB upload limit",
			mb, uploadLimitMB()))
	}
	if len(files) == 0 {
		// Text-only post, media behind a login wall, or everything was too
		// big to upload (already reported above) — send what we have.
		if caption == "" {
			return nil
		}
		for _, part := range splitText(caption, 4096) {
			reply(bot, chatID, part)
		}
		return nil
	}
	return sendMedia(bot, chatID, files, caption)
}

// download fetches the post's media into dir, preferring gallery-dl (handles
// photos, carousels and videos) and falling back to yt-dlp for videos.
func download(dir, url string) (files []string, caption string, missing int, err error) {
	var errs []string

	// TikTok: without a logged-in sessionid yt-dlp can't get past the login
	// wall, so tikwm is the working path. When cookies ARE configured, prefer
	// yt-dlp (official route, nothing leaves for a third party) and keep tikwm
	// as the fallback below.
	if tiktokHost.MatchString(url) && cookieArgs() == nil {
		files, caption, tErr := downloadTikTok(dir, url)
		if tErr == nil {
			return files, caption, 0, nil
		}
		if errors.Is(tErr, errTooLarge) {
			return nil, caption, 0, tErr
		}
		errs = append(errs, "tikwm: "+tErr.Error())
	}

	// TikTok skips gallery-dl: its TikTok extractor shells out to yt-dlp for
	// the actual download anyway, so go straight there.
	if _, lookErr := exec.LookPath("gallery-dl"); lookErr == nil && !tiktokHost.MatchString(url) {
		args := append(append(cookieArgs(), proxyArgs()...), "-D", dir, "--write-metadata", url)
		out, runErr := exec.Command("gallery-dl", args...).CombinedOutput()
		if runErr != nil {
			errs = append(errs, "gallery-dl: "+lastLine(out))
		}
		if files = collectMedia(dir); len(files) > 0 {
			return files, readCaption(dir), 0, nil
		}
	}

	// --write-thumbnail is how photos get downloaded: yt-dlp won't fetch
	// Instagram images as media (github.com/yt-dlp/yt-dlp/issues/7569), but a
	// photo post's highest-res "thumbnail" IS the photo, and this way it comes
	// through yt-dlp's own HTTP stack — the same one that works for videos.
	args := append(append(cookieArgs(), proxyArgs()...),
		"-o", filepath.Join(dir, "%(playlist_index|0)s-%(id)s.%(ext)s"),
		"--write-info-json", "--ignore-no-formats-error",
		"--write-thumbnail", "--convert-thumbnails", "jpg", url)
	// Instagram rate-limits anonymous requests and then serves empty media
	// responses for a short while; one delayed retry rides that out. TikTok
	// doesn't do this, so a failure there is final — don't stall for 20s.
	attempts := 2
	if tiktokHost.MatchString(url) {
		attempts = 1
	}
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			time.Sleep(20 * time.Second)
		}
		out, runErr := exec.Command("yt-dlp", args...).CombinedOutput()
		if runErr != nil {
			errs = append(errs, "yt-dlp: "+lastLine(out))
		}
		removePosterImages(dir)
		missing = fetchMissingPhotos(dir)
		if files = collectMedia(dir); len(files) > 0 {
			break
		}
	}
	caption = readCaption(dir)
	if len(files) > 0 || caption != "" {
		return files, caption, missing, nil
	}
	// Cookies were configured but yt-dlp still failed (expired session, or a
	// video it can't reach) — fall back to tikwm rather than giving up.
	if tiktokHost.MatchString(url) && cookieArgs() != nil {
		files, caption, tErr := downloadTikTok(dir, url)
		if tErr == nil {
			return files, caption, 0, nil
		}
		if errors.Is(tErr, errTooLarge) {
			return nil, caption, 0, tErr
		}
		errs = append(errs, "tikwm: "+tErr.Error())
	}
	return nil, "", 0, fmt.Errorf("%s", withCookieHint(strings.Join(errs, "\n")))
}

// tikwmResp is the subset we need of tikwm.com's response. "play" is the
// watermark-free MP4, "hdplay" the higher-bitrate one; "images" is non-empty
// for TikTok photo-mode (slideshow) posts, which have no video at all.
type tikwmData struct {
	ID     string   `json:"id"`
	Title  string   `json:"title"`
	Play   string   `json:"play"`
	HDPlay string   `json:"hdplay"`
	Size   int64    `json:"size"`
	HDSize int64    `json:"hd_size"`
	Images []string `json:"images"`
}

type tikwmResp struct {
	Code int       `json:"code"`
	Msg  string    `json:"msg"`
	Data tikwmData `json:"data"`
}

// pickTikTokVideo chooses which render to fetch. tikwm reports each one's
// size up front, so an oversized video can be caught before spending the
// bandwidth: prefer HD when it fits under Telegram's cap, fall back to the
// standard render when HD doesn't, and otherwise return the smaller of the
// two so the size reported to the user is the best case.
func pickTikTokVideo(d tikwmData) (src string, size int64) {
	fits := func(n int64) bool { return n > 0 && n <= telegramUploadLimit }
	switch {
	case d.HDPlay != "" && fits(d.HDSize):
		return d.HDPlay, d.HDSize
	case d.Play != "" && fits(d.Size):
		return d.Play, d.Size
	case d.HDPlay != "" && d.Play != "" && d.HDSize > 0 && d.Size > 0:
		if d.HDSize <= d.Size {
			return d.HDPlay, d.HDSize
		}
		return d.Play, d.Size
	case d.HDPlay != "":
		return d.HDPlay, d.HDSize
	}
	return d.Play, d.Size
}

// tikwmFetch performs one tikwm API lookup.
func tikwmFetch(link string) (tikwmResp, error) {
	var r tikwmResp
	req, err := http.NewRequest("GET",
		"https://www.tikwm.com/api/?hd=1&url="+url.QueryEscape(link), nil)
	if err != nil {
		return r, err
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := httpClient.Do(req)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return r, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return r, err
	}
	if r.Code != 0 {
		return r, fmt.Errorf("%s", r.Msg)
	}
	return r, nil
}

// downloadTikTok resolves a TikTok post through tikwm's public API.
// TikTok login-walls anonymous access to its own API — even for public videos
// (their oEmbed endpoint still serves the caption, but no media URL) — so
// yt-dlp can only fetch them with a logged-in sessionid cookie. tikwm does the
// authenticated resolution server-side and hands back plain CDN URLs, which we
// then fetch through httpClient so MEDIA_PROXY still applies.
//
// The tradeoff: every TikTok link is sent to a third party. When cookies are
// configured, download() prefers yt-dlp and never calls this.
func downloadTikTok(dir, link string) (files []string, caption string, err error) {
	// One retry: a single run during testing came back successful but with an
	// empty title, which never reproduced. Cheap insurance against a flaky
	// upstream, same as fetchMissingPhotos does for CDN fetches.
	r, err := tikwmFetch(link)
	if err != nil || (r.Data.Title == "" && r.Data.Play == "" && len(r.Data.Images) == 0) {
		time.Sleep(2 * time.Second)
		if retry, retryErr := tikwmFetch(link); retryErr == nil {
			r, err = retry, nil
		}
	}
	if err != nil {
		return nil, "", err
	}
	caption = r.Data.Title

	id := r.Data.ID
	if id == "" {
		id = "tiktok"
	}
	if len(r.Data.Images) > 0 { // photo-mode post: send the stills as a gallery
		for i, img := range r.Data.Images {
			dest := filepath.Join(dir, fmt.Sprintf("%03d-%s.jpg", i+1, id))
			if err := downloadFile(img, dest); err != nil {
				log.Printf("tiktok image %d: %v", i+1, err)
				continue
			}
			files = append(files, dest)
		}
		if len(files) == 0 {
			return nil, caption, fmt.Errorf("no images could be downloaded")
		}
		return files, caption, nil
	}

	src, size := pickTikTokVideo(r.Data)
	if src == "" {
		return nil, caption, fmt.Errorf("no media URL in response")
	}
	if size > telegramUploadLimit {
		// tikwm reports the size up front, so don't spend the bandwidth
		// pulling a file Telegram will refuse.
		return nil, caption, fmt.Errorf("video is %.0f MB — %w of %d MB",
			float64(size)/(1<<20), errTooLarge, uploadLimitMB())
	}
	dest := filepath.Join(dir, id+".mp4")
	if err := downloadFile(src, dest); err != nil {
		return nil, caption, err
	}
	return []string{dest}, caption, nil
}

// loginWall matches the downloaders' "you need to be logged in" failures.
// Instagram and TikTok word it differently, but the fix is the same for both.
var loginWall = regexp.MustCompile(`(?i)requir(?:ing|es|ed) login|login required|rate-?limit`)

// withCookieHint turns a raw downloader error into something actionable —
// the raw text tells you to pass cookies but not which knob this bot exposes.
func withCookieHint(msg string) string {
	if !loginWall.MatchString(msg) {
		return msg
	}
	if cookieArgs() == nil {
		return msg + "\n\n⚠️ No cookies are configured. Set INSTAGRAM_COOKIES_FILE " +
			"(or COOKIES_FROM_BROWSER) to a session logged into that site — see the README."
	}
	return msg + "\n\n⚠️ The configured cookies were rejected — they may have expired " +
		"or not cover this site. Export a fresh cookies.txt."
}

// cookieArgs builds authentication flags shared by both downloaders from
// INSTAGRAM_COOKIES_FILE (Netscape cookies.txt) or COOKIES_FROM_BROWSER
// (e.g. "chrome", "firefox", "safari").
func cookieArgs() []string {
	if f := os.Getenv("INSTAGRAM_COOKIES_FILE"); f != "" {
		return []string{"--cookies", f}
	}
	if b := os.Getenv("COOKIES_FROM_BROWSER"); b != "" {
		return []string{"--cookies-from-browser", b}
	}
	return nil
}

// lastLine returns the final non-empty line of tool output — where
// gallery-dl and yt-dlp put their actual error message.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return "unknown error"
	}
	return lines[len(lines)-1]
}

// removePosterImages deletes the thumbnail images yt-dlp writes next to
// video files: --write-thumbnail exists here to fetch photo posts, but it
// also saves a poster frame for every real video, which would otherwise be
// sent as an extra photo.
func removePosterImages(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	base := func(name string) string { return strings.TrimSuffix(name, filepath.Ext(name)) }
	hasVideo := map[string]bool{}
	for _, e := range entries {
		if videoExts[strings.ToLower(filepath.Ext(e.Name()))] {
			hasVideo[base(e.Name())] = true
		}
	}
	for _, e := range entries {
		if photoExts[strings.ToLower(filepath.Ext(e.Name()))] && hasVideo[base(e.Name())] {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func collectMedia(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, e := range entries {
		ext := strings.ToLower(filepath.Ext(e.Name()))
		if photoExts[ext] || videoExts[ext] {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	// Keep carousel order: yt-dlp files are named "<playlist_index>-<id>.<ext>",
	// so compare the numeric prefix when both sides have one.
	sort.Slice(files, func(i, j int) bool {
		a, b := filepath.Base(files[i]), filepath.Base(files[j])
		ai, aok := leadingInt(a)
		bi, bok := leadingInt(b)
		if aok && bok && ai != bi {
			return ai < bi
		}
		return a < b
	})
	return files
}

// splitOversized separates out files Telegram will refuse to upload,
// returning the sendable ones plus the sizes (in MB) of those dropped.
func splitOversized(files []string) (ok []string, tooBigMB []float64) {
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil && fi.Size() > telegramUploadLimit {
			tooBigMB = append(tooBigMB, float64(fi.Size())/(1<<20))
			continue
		}
		ok = append(ok, f)
	}
	return ok, tooBigMB
}

func leadingInt(s string) (int, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:i])
	return n, err == nil
}

// fetchMissingPhotos fills the gap yt-dlp leaves on Instagram photo posts:
// it indexes every carousel item and writes metadata, but only downloads
// video formats. For each entry that produced no media file, grab the
// highest-resolution thumbnail — which for photo items is the photo itself.
// Returns how many items could not be fetched.
func fetchMissingPhotos(dir string) (failed int) {
	metas, _ := filepath.Glob(filepath.Join(dir, "*.info.json"))
	have := map[string]bool{}
	for _, f := range collectMedia(dir) {
		name := filepath.Base(f)
		have[strings.TrimSuffix(name, filepath.Ext(name))] = true
	}
	for _, m := range metas {
		base := strings.TrimSuffix(filepath.Base(m), ".info.json")
		if have[base] {
			continue
		}
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var meta struct {
			Type       string `json:"_type"`
			Thumbnails []struct {
				URL string `json:"url"`
			} `json:"thumbnails"`
		}
		if json.Unmarshal(data, &meta) != nil || meta.Type == "playlist" || len(meta.Thumbnails) == 0 {
			continue
		}
		url := meta.Thumbnails[len(meta.Thumbnails)-1].URL // last = highest resolution
		err = downloadFile(url, filepath.Join(dir, base+".jpg"))
		if err != nil { // CDN fetches fail transiently; one retry is usually enough
			err = downloadFile(url, filepath.Join(dir, base+".jpg"))
		}
		if err != nil {
			log.Printf("photo download failed for %s: %v", base, err)
			failed++
		}
	}
	return failed
}

func downloadFile(url, dest string) error {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, resp.Body)
	return err
}

// readCaption pulls the post text out of the metadata sidecars: "description"
// for Instagram (and all yt-dlp info.json files), "content" for gallery-dl's
// Twitter metadata.
func readCaption(dir string) string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var meta struct {
			Description string `json:"description"`
			Content     string `json:"content"`
		}
		if json.Unmarshal(data, &meta) == nil {
			if meta.Description != "" {
				return meta.Description
			}
			if meta.Content != "" {
				return meta.Content
			}
		}
	}
	return ""
}

func sendMedia(bot *tgbotapi.BotAPI, chatID int64, files []string, caption string) error {
	// Attach as much of the caption as fits on the gallery itself (Telegram
	// caps media captions at 1024 chars); any overflow is sent as a
	// follow-up text message.
	mediaCaption := caption
	if len(mediaCaption) > captionLimit {
		mediaCaption = splitText(caption, captionLimit)[0]
	}
	rest := strings.TrimSpace(strings.TrimPrefix(caption, mediaCaption))

	if len(files) == 1 {
		if err := sendSingle(bot, chatID, files[0], mediaCaption); err != nil {
			return err
		}
	} else {
		for start := 0; start < len(files); start += 10 {
			end := min(start+10, len(files))
			chunk := files[start:end]
			if len(chunk) == 1 { // albums need >=2 items
				if err := sendSingle(bot, chatID, chunk[0], ""); err != nil {
					return err
				}
				break
			}
			var media []interface{}
			for i, f := range chunk {
				item := inputMedia(f)
				if start == 0 && i == 0 && mediaCaption != "" {
					switch m := item.(type) {
					case tgbotapi.InputMediaPhoto:
						m.Caption = mediaCaption
						item = m
					case tgbotapi.InputMediaVideo:
						m.Caption = mediaCaption
						item = m
					}
				}
				media = append(media, item)
			}
			if _, err := bot.SendMediaGroup(tgbotapi.NewMediaGroup(chatID, media)); err != nil {
				return err
			}
		}
	}

	if rest != "" {
		for _, part := range splitText(rest, 4096) {
			reply(bot, chatID, part)
		}
	}
	return nil
}

func sendSingle(bot *tgbotapi.BotAPI, chatID int64, file, caption string) error {
	ext := strings.ToLower(filepath.Ext(file))
	var msg tgbotapi.Chattable
	if videoExts[ext] {
		v := tgbotapi.NewVideo(chatID, tgbotapi.FilePath(file))
		v.Caption = caption
		msg = v
	} else {
		p := tgbotapi.NewPhoto(chatID, tgbotapi.FilePath(file))
		p.Caption = caption
		msg = p
	}
	_, err := bot.Send(msg)
	return err
}

func inputMedia(file string) interface{} {
	if videoExts[strings.ToLower(filepath.Ext(file))] {
		return tgbotapi.NewInputMediaVideo(tgbotapi.FilePath(file))
	}
	return tgbotapi.NewInputMediaPhoto(tgbotapi.FilePath(file))
}

func splitText(s string, limit int) []string {
	var parts []string
	for len(s) > limit {
		cut := strings.LastIndex(s[:limit], "\n")
		if cut <= 0 {
			cut = limit
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
		}
		parts = append(parts, s[:cut])
		s = s[cut:]
	}
	return append(parts, s)
}

func reply(bot *tgbotapi.BotAPI, chatID int64, text string) {
	if _, err := bot.Send(tgbotapi.NewMessage(chatID, text)); err != nil {
		log.Printf("send failed: %v", err)
	}
}
