package main

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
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
	"sync"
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

// Twitter/X links aren't downloaded — they're rewritten to fixupx.com
// (FixTweet), whose embed lets Telegram render the video/images inline.
var twitterHost = regexp.MustCompile(`(?i)^(https?://)(?:www\.|mobile\.)?(?:x\.com|twitter\.com)/`)

// tweetPath captures "user/status/id" from a cleaned X/Twitter post link.
var tweetPath = regexp.MustCompile(`(?i)^https?://[^/]+/([A-Za-z0-9_]{1,15}/status/[0-9]+)`)

// fxClient talks to FxTwitter's API. It's not Instagram traffic, so it skips
// MEDIA_PROXY.
var fxClient = &http.Client{Timeout: 10 * time.Second}

// gtClient talks to Google's free, unofficial translate endpoint (no API key).
// Google 429s the HTTP/2 fingerprint of Go's default transport here while the
// identical request over HTTP/1.1 passes, so NextProtos is pinned to http/1.1
// and ForceAttemptHTTP2 cleared — DefaultTransport sets it, and it would
// re-enable h2 otherwise. Not Instagram traffic, so it skips MEDIA_PROXY.
var gtClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ForceAttemptHTTP2 = false
	tr.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	return &http.Client{Timeout: 15 * time.Second, Transport: tr}
}()

// gtHosts are Google frontends serving the same translate endpoint. They
// rate-limit separately, so on a 429 rotating to the next one often succeeds
// where waiting on a single host would not.
var gtHosts = []string{
	"translate.googleapis.com",
	"translate.google.com",
	"clients5.google.com",
}

// gtMaxChunk keeps each request's q short enough that the endpoint doesn't
// truncate it. Longer input is split on line boundaries.
const gtMaxChunk = 1500

// gtRetryDelays spreads ~22s of backoff over 5 attempts, enough to outlast a
// typical sticky-429 window; Google's rate limits on this endpoint are sticky.
var gtRetryDelays = []time.Duration{time.Second, 3 * time.Second, 6 * time.Second, 12 * time.Second}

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

// Instagram's CDN and API reject non-browser user agents from some networks —
// a stale Chrome version is enough for the API to answer "useragent mismatch",
// so this tracks a current release (same UA gallery-dl defaults to).
const browserUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"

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
		// Profile links go through the lookup path, not the downloader —
		// gallery-dl would otherwise start pulling the whole account.
		if user := instagramProfileUser(os.Args[1]); user != "" {
			p, err := fetchProfile(user)
			if err != nil {
				log.Fatalf("%v", err)
			}
			fmt.Printf("@%s — %s\n%s\npic: %.100s\n", p.Username, p.FullName, p.Biography, p.ProfilePicURL)
			for _, e := range p.Timeline.Edges {
				fmt.Printf("post %s video=%v\n", e.Node.Shortcode, e.Node.IsVideo)
			}
			return
		}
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
			if cq.Message == nil {
				continue
			}
			if path, ok := strings.CutPrefix(cq.Data, "tr:"); ok {
				translateTweet(bot, cq.Message, path)
				continue
			}
			username, ok := strings.CutPrefix(cq.Data, "posts:")
			if !ok {
				continue
			}
			go func(d dest, username string) {
				if err := handleLastPost(bot, d, username); err != nil {
					log.Printf("last post @%s: %v", username, err)
					reply(bot, d, fmt.Sprintf("Couldn't fetch the last post of @%s\n%v", username, err))
				}
			}(dest{cq.Message.Chat.ID, cq.Message.MessageID}, username)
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
		d := dest{msg.Chat.ID, msg.MessageID}
		if len(urls) == 0 {
			reply(bot, d, "Send or forward me an Instagram, TikTok or X/Twitter post link and I'll return its photos, videos and caption.")
			continue
		}

		go func(d dest, urls []string) {
			for _, url := range urls {
				if twitterHost.MatchString(url) {
					handleTweet(bot, d, url)
					continue
				}
				if tiktokProfile(url) {
					reply(bot, d, "That's a TikTok profile — send me a link to a single video.")
					continue
				}
				if user := instagramProfileUser(url); user != "" {
					if err := handleProfile(bot, d, user); err != nil {
						log.Printf("profile %s: %v", user, err)
						reply(bot, d, fmt.Sprintf("Couldn't fetch profile @%s\n%v", user, err))
					}
					continue
				}
				if err := handleURL(bot, d, url); err != nil {
					log.Printf("failed %s: %v", url, err)
					reply(bot, d, fmt.Sprintf("Couldn't fetch %s\n%v", url, err))
				}
			}
		}(d, urls)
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
// dest is where a response goes: the chat, plus the message it answers. Every
// post and error is threaded under the message that carried the link, so a
// busy group chat still shows which link each reply belongs to.
type dest struct {
	chatID  int64
	replyTo int
}

// apply stamps the destination onto any outgoing message config.
func (d dest) apply(c *tgbotapi.BaseChat) {
	c.ChatID = d.chatID
	c.ReplyToMessageID = d.replyTo
	// Downloads are slow enough that the source message may be gone by the
	// time we answer — send it anyway rather than dropping the result.
	c.AllowSendingWithoutReply = true
}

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
		Edges []igEdge `json:"edges"`
	} `json:"edge_owner_to_timeline_media"`
}

type igEdge struct {
	Node igPost `json:"node"`
}

type igPost struct {
	Shortcode string `json:"shortcode"`
	IsVideo   bool   `json:"is_video"`
}

// errNoAccount marks a username Instagram doesn't know — a dead end, so the
// fallbacks in fetchProfile stop instead of asking the next surface.
var errNoAccount = errors.New("no such account")

// errUnauthorized marks Instagram's soft block: it answers 401 (sometimes 403)
// to anonymous callers whose IP has been making API requests, even for public
// accounts. Carried up so the reply can suggest cookies.
var errUnauthorized = errors.New("unauthorized")

// instagramCookies parses the Netscape cookies.txt at INSTAGRAM_COOKIES_FILE
// and returns its instagram.com cookies. The downloaders receive the file
// itself (cookieArgs); our own API calls need the values, so a configured
// session authenticates profile lookups too. Read once — the file is mounted
// read-only, and a bad path shouldn't log on every lookup.
var instagramCookies = sync.OnceValue(func() []*http.Cookie {
	f := os.Getenv("INSTAGRAM_COOKIES_FILE")
	if f == "" {
		return nil
	}
	data, err := os.ReadFile(f)
	if err != nil {
		log.Printf("cookies file %s: %v", f, err)
		return nil
	}
	var cookies []*http.Cookie
	for _, line := range strings.Split(string(data), "\n") {
		// "#HttpOnly_" is a comment-looking prefix on real cookie lines.
		line = strings.TrimPrefix(strings.TrimSpace(line), "#HttpOnly_")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// domain, includeSubdomains, path, secure, expiry, name, value
		fields := strings.Split(line, "\t")
		if len(fields) != 7 || !strings.Contains(fields[0], "instagram.com") {
			continue
		}
		cookies = append(cookies, &http.Cookie{Name: fields[5], Value: fields[6]})
	}
	return cookies
})

// igRequest builds a request Instagram's web frontend would recognise. The
// csrftoken cookie is self-issued and echoed back in X-CSRFToken — Instagram
// only checks that the two match, which is how the logged-out web app and
// gallery-dl bootstrap themselves.
func igRequest(rawurl, referer string, api bool) (*http.Request, error) {
	req, err := http.NewRequest("GET", rawurl, nil)
	if err != nil {
		return nil, err
	}
	csrf := randomHex(16)
	req.Header.Set("User-Agent", browserUA)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Referer", referer)
	if api {
		req.Header.Set("Accept", "*/*")
		req.Header.Set("X-IG-App-ID", "936619743392459")
		req.Header.Set("X-ASBD-ID", "129477")
		req.Header.Set("X-IG-WWW-Claim", "0")
		req.Header.Set("X-CSRFToken", csrf)
		req.Header.Set("X-Requested-With", "XMLHttpRequest")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
	} else {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Sec-Fetch-Site", "none")
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", "document")
	}
	req.AddCookie(&http.Cookie{Name: "csrftoken", Value: csrf})
	for _, c := range instagramCookies() {
		if c.Name == "csrftoken" {
			// A real session's token has to match the header we send.
			req.Header.Set("X-CSRFToken", c.Value)
		}
		req.AddCookie(c)
	}
	return req, nil
}

// randomHex returns n random bytes hex-encoded, for the self-issued
// csrftoken.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "0123456789abcdef0123456789abcdef"[:n*2]
	}
	return hex.EncodeToString(b)
}

// igFetch performs one Instagram request and returns the body, mapping the
// statuses that mean "we're being blocked" onto errUnauthorized.
func igFetch(rawurl, referer string, api bool) ([]byte, error) {
	req, err := igRequest(rawurl, referer, api)
	if err != nil {
		return nil, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, errNoAccount
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return nil, fmt.Errorf("%w: HTTP %d", errUnauthorized, resp.StatusCode)
	default:
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// Profile pages are ~700 KB of inline JSON; cap the read so a redirect to
	// something unbounded can't run us out of memory.
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

// fetchProfile looks up an account's name, bio, avatar and recent posts.
//
// web_profile_info used to answer any caller that sent the web app's
// X-IG-App-ID header, but Instagram now soft-blocks unauthenticated requests —
// a server IP that has made a handful of them gets HTTP 401 even for public
// accounts. So we try three surfaces in turn: the API on www, the same API on
// i.instagram.com, and finally the profile page itself, whose inline JSON
// carries the same fields and is served more freely. Cookies from
// INSTAGRAM_COOKIES_FILE, when configured, are sent with all three.
func fetchProfile(username string) (igUser, error) {
	var user igUser
	attempts := []struct {
		label string
		fetch func() (igUser, error)
	}{
		{"www.instagram.com", func() (igUser, error) { return fetchProfileAPI("www.instagram.com", username) }},
		{"i.instagram.com", func() (igUser, error) { return fetchProfileAPI("i.instagram.com", username) }},
		{"profile page", func() (igUser, error) { return fetchProfileHTML(username) }},
	}
	var errs []string
	blocked := 0
	for _, a := range attempts {
		u, err := a.fetch()
		if err == nil {
			return u, nil
		}
		if errors.Is(err, errNoAccount) {
			return user, fmt.Errorf("%w: @%s", errNoAccount, username)
		}
		if errors.Is(err, errUnauthorized) {
			blocked++
		}
		errs = append(errs, fmt.Sprintf("%s: %v", a.label, err))
	}
	// Every surface refusing means Instagram is blocking this IP rather than
	// anything being wrong with the request — say that once instead of
	// repeating the same status three times.
	if blocked == len(attempts) {
		return user, fmt.Errorf("%s", withCookieHint(
			"Instagram is refusing anonymous requests from this IP (HTTP 401)"))
	}
	return user, fmt.Errorf("profile lookup failed\n%s", withCookieHint(strings.Join(errs, "\n")))
}

// fetchProfileAPI queries web_profile_info, which also returns the account's
// ~12 most recent posts.
func fetchProfileAPI(host, username string) (igUser, error) {
	var user igUser
	body, err := igFetch(
		"https://"+host+"/api/v1/users/web_profile_info/?username="+url.QueryEscape(username),
		"https://www.instagram.com/"+username+"/", true)
	if err != nil {
		return user, err
	}
	var payload struct {
		Data struct {
			User igUser `json:"user"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return user, fmt.Errorf("bad response: %w", err)
	}
	if payload.Data.User.Username == "" {
		return user, errNoAccount
	}
	return payload.Data.User, nil
}

// fetchProfileHTML scrapes the fields we need out of the profile page's inline
// JSON. It's the last resort: the page ships the same user record the API
// returns, but spread across several <script> payloads, so we pick out
// individual fields rather than parsing the whole document.
func fetchProfileHTML(username string) (igUser, error) {
	var user igUser
	body, err := igFetch("https://www.instagram.com/"+url.PathEscape(username)+"/",
		"https://www.instagram.com/", false)
	if err != nil {
		return user, err
	}
	html := string(body)
	rec := profileRecord(html, username)
	if rec == "" {
		// Served, but without the account's record — a login wall, or a
		// redirect to one. A username that doesn't exist comes back as 404
		// from igFetch, so don't claim that here.
		return user, fmt.Errorf("%w: page carries no profile record (login wall?)", errUnauthorized)
	}
	user.Username = jsonStringField(rec, "username")
	user.FullName = jsonStringField(rec, "full_name")
	user.Biography = jsonStringField(rec, "biography")
	user.ProfilePicURL = jsonStringField(rec, "profile_pic_url")
	for _, m := range igMediaNode.FindAllStringSubmatch(html, -1) {
		user.Timeline.Edges = append(user.Timeline.Edges,
			igEdge{Node: igPost{Shortcode: m[2], IsVideo: m[1] == "Video"}})
	}
	return user, nil
}

// profileRecord returns the stretch of the page holding the record for
// username. The page repeats the same shape for other accounts — post authors,
// suggested profiles — so name, bio and avatar have to be read from the block
// that names the account we asked for, where they sit a few hundred bytes
// after the username.
func profileRecord(html, username string) string {
	anchor := `"username":"` + strings.ToLower(username) + `"`
	for i := 0; ; i += len(anchor) {
		j := strings.Index(html[i:], anchor)
		if j < 0 {
			return ""
		}
		i += j
		if window := html[i:min(i+4096, len(html))]; strings.Contains(window, `"profile_pic_url":"`) {
			return window
		}
	}
}

// igMediaNode matches a post in the profile page's timeline: its GraphQL
// typename (XIGPolarisImageMedia / XIGPolarisVideoMedia) followed shortly by
// the shortcode. Pinned posts come first, same as in the API's edge list.
var igMediaNode = regexp.MustCompile(`"__typename":"XIGPolaris(Image|Video)Media"[^{}]{0,200}?"code":"([A-Za-z0-9_-]{5,})"`)

// jsonStringField pulls one JSON string value out of a blob of HTML,
// unescaping it the way a real parse would.
func jsonStringField(blob, key string) string {
	i := strings.Index(blob, `"`+key+`":"`)
	if i < 0 {
		return ""
	}
	rest := blob[i+len(key)+4:]
	for j := 0; j < len(rest); j++ {
		switch rest[j] {
		case '\\':
			j++
		case '"':
			var s string
			if err := json.Unmarshal([]byte(`"`+rest[:j]+`"`), &s); err != nil {
				return ""
			}
			return s
		}
	}
	return ""
}

// handleProfile replies with the account's profile photo, name and bio, plus
// an inline button that expands into the account's last posts.
func handleProfile(bot *tgbotapi.BotAPI, d dest, username string) error {
	stop := keepChatAction(bot, d.chatID, "upload_document")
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
		m := tgbotapi.NewMessage(d.chatID, caption)
		d.apply(&m.BaseChat)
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
	p := tgbotapi.NewPhoto(d.chatID, tgbotapi.FilePath(pic))
	d.apply(&p.BaseChat)
	p.Caption = caption
	p.ReplyMarkup = keyboard
	_, err = bot.Send(p)
	return err
}

// handleLastPost sends the account's most recent post — skipping reels —
// through the regular media pipeline.
func handleLastPost(bot *tgbotapi.BotAPI, d dest, username string) error {
	user, err := fetchProfile(username)
	if err != nil {
		return err
	}
	for _, edge := range user.Timeline.Edges {
		if edge.Node.IsVideo {
			continue
		}
		return handleURL(bot, d, "https://www.instagram.com/p/"+edge.Node.Shortcode+"/")
	}
	return fmt.Errorf("@%s has no recent non-reel posts", username)
}

func handleURL(bot *tgbotapi.BotAPI, d dest, url string) error {
	// "upload_document" shows as "sending a file…" — the most media-neutral
	// of Telegram's chat actions (there's no generic "sending media").
	stop := keepChatAction(bot, d.chatID, "upload_document")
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
		reply(bot, d, fmt.Sprintf("⚠️ %d media item(s) couldn't be downloaded", missing))
	}
	// Telegram rejects oversized uploads with "Request Entity Too Large",
	// which fails the whole album — drop those and send the rest.
	files, tooBig := splitOversized(files)
	for _, mb := range tooBig {
		reply(bot, d, fmt.Sprintf("⚠️ Skipped a %.0f MB file — over the %d MB upload limit",
			mb, uploadLimitMB()))
	}
	if len(files) == 0 {
		// Text-only post, media behind a login wall, or everything was too
		// big to upload (already reported above) — send what we have.
		if caption == "" {
			return nil
		}
		for _, part := range splitText(caption, 4096) {
			reply(bot, d, part)
		}
		return nil
	}
	return sendMedia(bot, d, files, caption)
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
var loginWall = regexp.MustCompile(`(?i)requir(?:ing|es|ed) login|login required|rate-?limit|unauthorized|HTTP 40[13]`)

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

func sendMedia(bot *tgbotapi.BotAPI, d dest, files []string, caption string) error {
	// Attach as much of the caption as fits on the gallery itself (Telegram
	// caps media captions at 1024 chars); any overflow is sent as a
	// follow-up text message.
	mediaCaption := caption
	if len(mediaCaption) > captionLimit {
		mediaCaption = splitText(caption, captionLimit)[0]
	}
	rest := strings.TrimSpace(strings.TrimPrefix(caption, mediaCaption))

	if len(files) == 1 {
		if err := sendSingle(bot, d, files[0], mediaCaption); err != nil {
			return err
		}
	} else {
		for start := 0; start < len(files); start += 10 {
			end := min(start+10, len(files))
			chunk := files[start:end]
			if len(chunk) == 1 { // albums need >=2 items
				if err := sendSingle(bot, d, chunk[0], ""); err != nil {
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
			g := tgbotapi.NewMediaGroup(d.chatID, media)
			g.ReplyToMessageID = d.replyTo
			if _, err := bot.SendMediaGroup(g); err != nil {
				return err
			}
		}
	}

	if rest != "" {
		for _, part := range splitText(rest, 4096) {
			reply(bot, d, part)
		}
	}
	return nil
}

func sendSingle(bot *tgbotapi.BotAPI, d dest, file, caption string) error {
	ext := strings.ToLower(filepath.Ext(file))
	var msg tgbotapi.Chattable
	if videoExts[ext] {
		v := tgbotapi.NewVideo(d.chatID, tgbotapi.FilePath(file))
		d.apply(&v.BaseChat)
		v.Caption = caption
		msg = v
	} else {
		p := tgbotapi.NewPhoto(d.chatID, tgbotapi.FilePath(file))
		d.apply(&p.BaseChat)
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

func reply(bot *tgbotapi.BotAPI, d dest, text string) {
	m := tgbotapi.NewMessage(d.chatID, text)
	d.apply(&m.BaseChat)
	if _, err := bot.Send(m); err != nil {
		log.Printf("send failed: %v", err)
	}
}

// handleTweet replies with the fixupx.com rewrite of an X/Twitter link. For
// posts that aren't in English it adds a "Translate to English" button, which
// swaps the link for FxTwitter's /en variant (see translateTweet).
func handleTweet(bot *tgbotapi.BotAPI, d dest, link string) {
	m := tgbotapi.NewMessage(d.chatID, twitterHost.ReplaceAllString(link, "${1}fixupx.com/"))
	d.apply(&m.BaseChat)
	if match := tweetPath.FindStringSubmatch(link); match != nil {
		lang, _, err := tweetPost(match[1])
		if err != nil {
			log.Printf("tweet lang %s: %v", match[1], err)
		} else if translatable(lang) {
			m.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(tgbotapi.NewInlineKeyboardRow(
				tgbotapi.NewInlineKeyboardButtonData("Translate to English", "tr:"+match[1]),
			))
		}
	}
	if _, err := bot.Send(m); err != nil {
		log.Printf("send failed: %v", err)
	}
}

// tweetPost looks up a post's language and text through FxTwitter's API.
// The text feeds the fallback translation (see googleTranslate).
func tweetPost(path string) (lang, text string, err error) {
	req, err := http.NewRequest("GET", "https://api.fxtwitter.com/"+path, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", browserUA)
	resp, err := fxClient.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var r struct {
		Tweet struct {
			Lang string `json:"lang"`
			Text string `json:"text"`
		} `json:"tweet"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", "", err
	}
	return r.Tweet.Lang, r.Tweet.Text, nil
}

// translatable reports whether a post's language warrants a translate
// button. X tags posts without real text as "und" or "zxx", and uses
// three-letter q* codes for media-only, hashtag-only and similar posts.
func translatable(lang string) bool {
	lang = strings.ToLower(lang)
	switch {
	case lang == "", lang == "en", lang == "und", lang == "zxx":
		return false
	case len(lang) == 3 && lang[0] == 'q':
		return false
	}
	return true
}

// translateTweet swaps a tweet reply for its English version and drops the
// button. When FxTwitter has a translation, the link is edited to the /en
// variant and Telegram regenerates the embed. When it doesn't — their
// translation silently falls back to the original text for some posts, e.g.
// very long ones — the post text is translated with Google's free endpoint
// instead and edited in above the original link, so the embed stays.
func translateTweet(bot *tgbotapi.BotAPI, msg *tgbotapi.Message, path string) {
	text := ""
	if fxTranslated(path) {
		text = "https://fixupx.com/" + path + "/en"
	} else {
		lang, tweet, err := tweetPost(path)
		if err == nil {
			var translated string
			translated, err = googleTranslate(tweet, lang, "en")
			if err == nil && translated != "" {
				// Telegram edits cap at 4096 chars; keep room for the link.
				if len(translated) > 3600 {
					translated = splitText(translated, 3600)[0] + "…"
				}
				text = "🌐 " + translated + "\n\nhttps://fixupx.com/" + path
			}
		}
		if err != nil {
			log.Printf("translate %s: %v", path, err)
			text = "https://fixupx.com/" + path + "/en" // still show the embed
		}
	}
	edit := tgbotapi.NewEditMessageText(msg.Chat.ID, msg.MessageID, text)
	if _, err := bot.Send(edit); err != nil {
		log.Printf("translate %s: %v", path, err)
	}
}

// fxTranslated reports whether FxTwitter serves an English translation for a
// post. Their /en page always renders; when their translation service fails
// the page just shows the original text, so the rendered embed has to be
// checked for the translation marker rather than assumed.
func fxTranslated(path string) bool {
	req, err := http.NewRequest("GET", "https://fixupx.com/"+path+"/en", nil)
	if err != nil {
		return false
	}
	// The embed page is only served to crawler user agents; browsers get
	// redirected to x.com.
	req.Header.Set("User-Agent", "TelegramBot (like TwitterBot)")
	resp, err := fxClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false
	}
	return strings.Contains(string(body), "📑 Translated from")
}

// googleTranslate translates text through Google's free, unofficial
// /translate_a/single endpoint — the same wrapper as chronofever's admin
// panel (gtClient, gtHosts, gtRetryDelays up top handle its quirks).
func googleTranslate(text, from, to string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return text, nil
	}
	var out strings.Builder
	for _, chunk := range gtChunks(text, gtMaxChunk) {
		translated, err := gtTranslateChunk(chunk, from, to)
		if err != nil {
			return "", err
		}
		out.WriteString(translated)
	}
	return out.String(), nil
}

// gtError is a non-200 from the translate endpoint. Only 429s and 5xx are
// worth retrying; anything else fails fast.
type gtError struct{ code int }

func (e *gtError) Error() string { return fmt.Sprintf("google translate: HTTP %d", e.code) }

func gtTranslateChunk(text, from, to string) (string, error) {
	var lastErr error
	for attempt := 0; attempt <= len(gtRetryDelays); attempt++ {
		if attempt > 0 {
			time.Sleep(gtRetryDelays[attempt-1])
		}
		// Rotate hosts so consecutive attempts don't hit the same
		// rate-limit bucket.
		out, err := gtRequest(gtHosts[attempt%len(gtHosts)], text, from, to)
		if err == nil {
			return out, nil
		}
		var uerr *gtError
		if !errors.As(err, &uerr) || (uerr.code != http.StatusTooManyRequests && uerr.code < 500) {
			return "", err
		}
		lastErr = err
	}
	return "", lastErr
}

func gtRequest(host, text, from, to string) (string, error) {
	q := url.Values{}
	q.Set("client", "gtx")
	q.Set("sl", from)
	q.Set("tl", to)
	q.Set("dt", "t")
	q.Set("q", text)

	req, err := http.NewRequest("GET", "https://"+host+"/translate_a/single?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	// A browser-like UA avoids the endpoint rejecting default Go clients.
	req.Header.Set("User-Agent", browserUA)

	resp, err := gtClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return "", &gtError{code: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	// The response is a nested array:
	//
	//	[[["translated","source",...], ["seg2","src2",...]], null, "en", ...]
	//
	// Concatenate element [0] of each segment array in the first list.
	var root []json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return "", fmt.Errorf("decode translation: %w", err)
	}
	if len(root) == 0 {
		return "", nil
	}
	var segments []json.RawMessage
	if err := json.Unmarshal(root[0], &segments); err != nil {
		return "", fmt.Errorf("decode translation: %w", err)
	}
	var out strings.Builder
	for _, seg := range segments {
		var parts []json.RawMessage
		if err := json.Unmarshal(seg, &parts); err != nil || len(parts) == 0 {
			continue
		}
		var piece string
		if err := json.Unmarshal(parts[0], &piece); err != nil {
			continue
		}
		out.WriteString(piece)
	}
	return out.String(), nil
}

// gtChunks breaks text into pieces no larger than max bytes, preferring to cut
// on line boundaries and only hard-splitting when a single line already
// exceeds max.
func gtChunks(text string, max int) []string {
	if len(text) <= max {
		return []string{text}
	}
	var chunks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
	}
	for _, line := range strings.SplitAfter(text, "\n") {
		if len(line) > max {
			// A single line longer than max: flush what we have, then hard-split.
			flush()
			for len(line) > max {
				chunks = append(chunks, line[:max])
				line = line[max:]
			}
			cur.WriteString(line)
			continue
		}
		if cur.Len()+len(line) > max {
			flush()
		}
		cur.WriteString(line)
	}
	flush()
	return chunks
}
