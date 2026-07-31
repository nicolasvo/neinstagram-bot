package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

var supportedURL = regexp.MustCompile(`https?://(?:www\.|mobile\.)?(?:instagram\.com|x\.com|twitter\.com)/\S+`)

// Twitter/X links aren't downloaded — they're rewritten to xfixup.com
// (FixTweet), whose embed lets Telegram render the video/images inline.
var twitterHost = regexp.MustCompile(`(?i)^(https?://)(?:www\.|mobile\.)?(?:x\.com|twitter\.com)/`)

var (
	photoExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}
	videoExts = map[string]bool{".mp4": true, ".mov": true, ".webm": true, ".mkv": true}
)

const captionLimit = 1024

func main() {
	token := os.Getenv("TELEGRAM_BOT_TOKEN")
	if token == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN is not set")
	}

	bot, err := tgbotapi.NewBotAPI(token)
	if err != nil {
		log.Fatalf("telegram auth failed: %v", err)
	}
	log.Printf("authorized as @%s", bot.Self.UserName)

	allowed := parseAllowedUsers(os.Getenv("ALLOWED_USER_IDS"))

	u := tgbotapi.NewUpdate(0)
	u.Timeout = 30
	for update := range bot.GetUpdatesChan(u) {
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
			reply(bot, msg.Chat.ID, "Send or forward me an Instagram or X/Twitter post link and I'll return its photos, videos and caption.")
			continue
		}

		go func(chatID int64, urls []string) {
			for _, url := range urls {
				if twitterHost.MatchString(url) {
					reply(bot, chatID, twitterHost.ReplaceAllString(url, "${1}xfixup.com/"))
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
		urls[i] = strings.TrimRight(u, ").,>")
	}
	return urls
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

func handleURL(bot *tgbotapi.BotAPI, chatID int64, url string) error {
	bot.Send(tgbotapi.NewChatAction(chatID, "upload_photo"))

	dir, err := os.MkdirTemp("", "igbot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	files, caption, err := download(dir, url)
	if err != nil {
		return err
	}
	if len(files) == 0 && caption == "" {
		return fmt.Errorf("no media found (post may be private or login-walled — see cookies setup in README)")
	}
	if len(files) == 0 {
		// Text-only post (or media behind a login wall): send what we have.
		for _, part := range splitText(caption, 4096) {
			reply(bot, chatID, part)
		}
		return nil
	}
	return sendMedia(bot, chatID, files, caption)
}

// download fetches the post's media into dir, preferring gallery-dl (handles
// photos, carousels and videos) and falling back to yt-dlp for videos.
func download(dir, url string) (files []string, caption string, err error) {
	var errs []string

	if _, lookErr := exec.LookPath("gallery-dl"); lookErr == nil {
		args := append(cookieArgs(), "-D", dir, "--write-metadata", url)
		out, runErr := exec.Command("gallery-dl", args...).CombinedOutput()
		if runErr != nil {
			errs = append(errs, "gallery-dl: "+lastLine(out))
		}
		if files = collectMedia(dir); len(files) > 0 {
			return files, readCaption(dir), nil
		}
	}

	args := append(cookieArgs(),
		"-o", filepath.Join(dir, "%(id)s_%(playlist_index|0)s.%(ext)s"),
		"--write-info-json", "--ignore-no-formats-error", url)
	out, runErr := exec.Command("yt-dlp", args...).CombinedOutput()
	if runErr != nil {
		errs = append(errs, "yt-dlp: "+lastLine(out))
	}
	files = collectMedia(dir)
	caption = readCaption(dir)
	if len(files) > 0 || caption != "" {
		return files, caption, nil
	}
	return nil, "", fmt.Errorf("%s", strings.Join(errs, "\n"))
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
	sort.Strings(files) // keeps carousel order: files are numbered by the downloader
	return files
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
	mediaCaption := caption
	if len(mediaCaption) > captionLimit {
		mediaCaption = "" // too long to attach; sent as a separate message below
	}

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

	if caption != "" && mediaCaption == "" {
		for _, part := range splitText(caption, 4096) {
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
