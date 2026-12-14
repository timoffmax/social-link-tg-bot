package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/timoffmax/social-link-bot/config"
	"github.com/timoffmax/social-link-bot/model/api"
	"github.com/timoffmax/social-link-bot/model/api/request"
	"github.com/timoffmax/social-link-bot/model/api/request/message"
	"github.com/timoffmax/social-link-bot/model/api/request/payload"
	"github.com/timoffmax/social-link-bot/model/api/response"
	"github.com/timoffmax/social-link-bot/model/api/response/utils"
	"github.com/timoffmax/social-link-bot/model/settings"
	"github.com/timoffmax/social-link-bot/services"
)

var (
	processedUpdates = make(map[int64]bool)
	updatesMutex     sync.RWMutex
	botUsername      string // Bot's username, fetched on startup

	// updateSemaphore limits the number of concurrent update-processing goroutines
	// to prevent resource exhaustion under heavy load.
	updateSemaphore = make(chan struct{}, 10)

	// updateWg tracks all in-flight update goroutines for graceful shutdown.
	updateWg sync.WaitGroup
)

// botInfoMethod is the Bot API method that returns the bot's own user.
const botInfoMethod = "getMe"

// fetchBotInfo fetches the bot's info using the getMe API and stores the username
func fetchBotInfo() error {
	token := config.GetTgBotToken()
	url := fmt.Sprintf("https://api.telegram.org/bot%s/%s", token, botInfoMethod)

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(url)
	err = request.WithoutRequestURL(botInfoMethod, err)

	if err != nil {
		return fmt.Errorf("failed to fetch bot info: %w", err)
	}
	defer resp.Body.Close()

	var result struct {
		Ok     bool            `json:"ok"`
		Result response.TgUser `json:"result"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("failed to decode bot info: %w", err)
	}

	if !result.Ok {
		return fmt.Errorf("telegram API returned error for getMe")
	}

	botUsername = strings.ToLower(result.Result.Username)
	log.Printf("✅ Bot username fetched: @%s", botUsername)
	recordGroupPrivacy(result.Result.CanReadAllGroupMessages)

	return nil
}

// isTimezoneValid checks if a timezone is valid with fallback support
func isTimezoneValid(timezoneStr string) bool {
	// Try primary timezone first
	_, err := time.LoadLocation(timezoneStr)
	if err == nil {
		return true
	}

	// Handle Europe/Kyiv -> Europe/Kiev fallback
	if timezoneStr == "Europe/Kyiv" {
		_, err = time.LoadLocation("Europe/Kiev")
		return err == nil
	}

	// Handle Europe/Kiev -> Europe/Kyiv fallback
	if timezoneStr == "Europe/Kiev" {
		_, err = time.LoadLocation("Europe/Kyiv")
		return err == nil
	}

	return false
}

// loadTimezoneWithFallback loads a timezone with fallback support for UI display
func loadTimezoneWithFallback(timezoneStr string) *time.Location {
	// Try primary timezone first
	loc, err := time.LoadLocation(timezoneStr)
	if err == nil {
		return loc
	}

	// Handle Europe/Kyiv -> Europe/Kiev fallback
	if timezoneStr == "Europe/Kyiv" {
		loc, err = time.LoadLocation("Europe/Kiev")
		if err == nil {
			return loc
		}
	}

	// Handle Europe/Kiev -> Europe/Kyiv fallback
	if timezoneStr == "Europe/Kiev" {
		loc, err = time.LoadLocation("Europe/Kyiv")
		if err == nil {
			return loc
		}
	}

	// Final fallback to UTC
	return time.UTC
}

func listenForUpdates(ctx context.Context) {
	// Fetch bot info on startup
	if err := fetchBotInfo(); err != nil {
		log.Printf("⚠️ Warning: Could not fetch bot info: %v", err)
		log.Printf("📌 Commands with @botname mentions will be processed")
	}

	var offset int
	isFirstRun := true

	// Start a goroutine to periodically clean up old processed update IDs
	go func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cleanupOldUpdates()
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			log.Printf("🛑 Shutdown signal received, stopping update polling...")
			log.Printf("⏳ Waiting for %d in-flight updates to complete...", len(updateSemaphore))
			updateWg.Wait()
			log.Printf("✅ All in-flight updates completed, shutdown clean")
			return
		default:
			lastProcessedUpd := processRecentUpdates(offset, isFirstRun)

			if nil != lastProcessedUpd {
				offset = lastProcessedUpd.UpdateId + 1
			}

			isFirstRun = false
		}
	}
}

func processRecentUpdates(offset int, isFirstRun bool) *response.TgUpdate {
	var lastProcessedUpd *response.TgUpdate
	updates := getRecentUpdates(offset)

	if len(updates) == 0 {
		return nil
	}

	// Filter out old updates on first run
	var validUpdates []*response.TgUpdate
	for _, update := range updates {
		if isFirstRun && isUpdateTooOld(update) && (isPaymentUpdate(update) == false) {
			log.Printf("Skipping old update %d (too old for first run)", update.UpdateId)
			lastProcessedUpd = update
			continue
		}
		validUpdates = append(validUpdates, update)
	}

	// Process ALL updates concurrently, even single ones
	if len(validUpdates) > 0 {
		log.Printf("🚀 [CONCURRENT] Starting concurrent processing of %d update(s)", len(validUpdates))

		// Process each update in its own goroutine, bounded by semaphore.
		// Payment updates skip the semaphore: a pre-checkout query must be
		// answered within 10s (its own goroutine, no waiting for a busy slot),
		// and a payment is recorded here, before the next poll confirms the
		// offset (its thank-you and admin alert are sent in the background).
		for i, update := range validUpdates {
			isPayment := isPaymentRelatedUpdate(update)

			if isPayment == true {
				handlePaymentUpdate(update)
			}

			if isPayment == true {
				continue
			}

			updateWg.Add(1)

			go func(index int, upd *response.TgUpdate) {
				defer updateWg.Done()

				// Acquire semaphore slot (blocks if 10 goroutines are already running)
				updateSemaphore <- struct{}{}
				defer func() { <-updateSemaphore }()

				log.Printf("📱 [UPDATE-THREAD-%d] START: Processing update %d from user %d",
					index+1, upd.UpdateId, upd.Message.From.Id)
				processUpdate(upd)
				log.Printf("✅ [UPDATE-THREAD-%d] DONE: Finished update %d from user %d",
					index+1, upd.UpdateId, upd.Message.From.Id)
			}(i, update)
		}

		// Don't wait for goroutines to complete - let them run in background
		// This allows the bot to immediately fetch and process new updates
		log.Printf("🏃 [CONCURRENT] Launched %d update thread(s), continuing to poll for new updates", len(validUpdates))

		// Return the last update in the batch for offset tracking
		lastProcessedUpd = validUpdates[len(validUpdates)-1]
	}

	// If we had updates but all were filtered out, return the last filtered one
	if lastProcessedUpd == nil && len(updates) > 0 {
		lastProcessedUpd = updates[len(updates)-1]
	}

	return lastProcessedUpd
}

func getRecentUpdates(offset int) []*response.TgUpdate {
	updates := message.NewGetUpdates(payload.TgPlGetUpdates{
		Offset:         offset,
		AllowedUpdates: []string{"message", "callback_query", updateTypePreCheckoutQuery},
		Timeout:        5,   // Short polling timeout (5 seconds) for faster response to new messages
		Limit:          100, // Get up to 100 updates at once
	})

	respPayload := updates.ResponsePayload
	result := respPayload.Items

	return result
}

func processUpdate(upd *response.TgUpdate) {
	// Check for duplicate updates
	updatesMutex.Lock()
	if processedUpdates[int64(upd.UpdateId)] {
		log.Printf("🔄 [DUPLICATE] Skipping already processed update %d", upd.UpdateId)
		updatesMutex.Unlock()
		return
	}
	processedUpdates[int64(upd.UpdateId)] = true
	updatesMutex.Unlock()

	var origMessage response.TgMessage
	var origUser response.TgUser
	var origChat response.TgChat

	// Handle regular messages
	if 0 != upd.Message.MessageId {
		origMessage = upd.Message
		origUser = origMessage.From
		origChat = origMessage.Chat
		log.Printf("Processing update %d, message %d from user %d in chat %d (type: %s, title: %s)", upd.UpdateId, origMessage.MessageId, origUser.Id, origChat.Id, origChat.Type, origChat.Title)
		log.Printf("Original message text: %s", origMessage.Text)
	}

	// Handle callback queries (button presses)
	if upd.CallbackQuery.Id != "" {
		log.Printf("📱 Processing callback query: %s from user %d", upd.CallbackQuery.Data, upd.CallbackQuery.From.Id)
		handleCallbackQuery(&upd.CallbackQuery)
		return
	}

	// A group upgraded to a supergroup gets a new id: its paid bonus
	// downloads and settings move with it.
	if origMessage.MigrateToChatId != 0 {
		moveUpgradedGroup(origChat.Id, int64(origMessage.MigrateToChatId))
	}

	if 0 == origUser.Id {
		return
	}

	// Handle bot commands first (before processing social media links)
	if strings.HasPrefix(origMessage.Text, "/") {
		handleBotCommand(&origMessage, &origChat, &origUser)
		return
	}

	// A reply to the bug report prompt is a report, even when it has a link
	// or an owner's admin flow is active.
	if handleReportPromptReply(&origMessage, &origChat, &origUser) == true {
		return
	}

	// Handle admin state text input (blog add/edit flows)
	if handleAdminStateInput(&origMessage, &origChat, &origUser) {
		return
	}

	// Get original social media links
	socialLinks := utils.GetAllSocialLinks(&origMessage, origChat.Id)

	log.Printf("Found %d social media links: %v", len(socialLinks), socialLinks)

	if len(socialLinks) == 0 {
		return
	}

	// Initialize smart downloader
	downloader := services.NewSmartDownloader()

	// Check if downloader is available, fallback to fixed links if not
	if !downloader.IsAvailable() {
		log.Println("Downloader not available, falling back to fixed links")
		sendFixedLinks(&origMessage, &origChat)
		return
	}

	// Check for Twitter threads before processing
	twitterThreads := detectTwitterThreads(socialLinks)
	if len(twitterThreads) > 0 {
		log.Printf("🧵 [THREAD] Detected %d Twitter thread(s)", len(twitterThreads))
		for i, thread := range twitterThreads {
			log.Printf("🧵 [THREAD-%d] Processing thread with %d tweets", i+1, len(thread.URLs))
			processTwitterThread(thread, &origChat, &origMessage, downloader)
		}
		return
	}

	// Check for automatic Twitter thread discovery from single URLs (only for 1-2 URLs to avoid overhead)
	if len(socialLinks) <= 2 {
		autoThreads := discoverTwitterThreads(socialLinks, downloader)
		if len(autoThreads) > 0 {
			log.Printf("🧵 [AUTO-THREAD] Discovered %d automatic thread(s)", len(autoThreads))
			for i, thread := range autoThreads {
				log.Printf("🧵 [AUTO-THREAD-%d] Processing discovered thread with %d tweets", i+1, len(thread.URLs))
				processTwitterThread(thread, &origChat, &origMessage, downloader)
			}
			return
		}
	}

	// Check daily media limit before processing
	if shouldEnforceLimit(int64(origUser.Id), origChat.Id, origUser.Username, origMessage.MessageId) {
		return
	}

	// Process social media links concurrently for better performance
	if len(socialLinks) == 1 {
		// Single link - process directly (no need for goroutine overhead)
		log.Printf("🔗 [SINGLE] Processing link: %s", socialLinks[0])
		processMediaDownload(socialLinks[0], &origChat, &origMessage, downloader)
		log.Printf("🏁 [SINGLE] Finished processing link: %s", socialLinks[0])
	} else {
		// Multiple links - process concurrently with goroutines
		log.Printf("🚀 [MULTI-THREAD] Starting concurrent processing of %d links", len(socialLinks))
		var wg sync.WaitGroup

		for i, socialUrl := range socialLinks {
			wg.Add(1)
			go func(index int, url string) {
				defer wg.Done()
				log.Printf("🔗 [THREAD-%d] START: Processing link %d/%d: %s", index+1, index+1, len(socialLinks), url)
				processMediaDownload(url, &origChat, &origMessage, downloader)
				log.Printf("🏁 [THREAD-%d] DONE: Finished processing link %d/%d: %s", index+1, index+1, len(socialLinks), url)
			}(i, socialUrl)
		}

		log.Printf("⏳ [MULTI-THREAD] Waiting for all %d threads to complete...", len(socialLinks))
		wg.Wait()
		log.Printf("✅ [MULTI-THREAD] All %d links processed successfully", len(socialLinks))
	}
}

func sendFixedLinks(origMessage *response.TgMessage, origChat *response.TgChat) {
	fixedLinks := utils.GetAllLinks(origMessage)

	for _, fixedUrl := range fixedLinks {
		requestPayload := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
		}

		requestPayload.Text = fixedUrl

		response := message.NewSendMessage(requestPayload)
		services.LogTelegramMessage(origChat.Id, "fixed-link", response != nil, "")
	}
}

func processMediaDownload(url string, origChat *response.TgChat, origMessage *response.TgMessage, downloader *services.SmartDownloader) {
	log.Printf("🚀 [DEBUG] Starting processMediaDownload for URL: %s", url)

	// Start sending chat action indicators so users see "uploading video..." while we work
	stopAction := make(chan struct{})

	go func() {
		action := guessChatAction(url)

		actionPayload := payload.TgPlSendChatAction{
			ChatId: origChat.Id,
			Action: action,
		}

		// Send immediately, then every 4 seconds (Telegram expires actions after 5s)
		message.NewSendChatAction(actionPayload)

		ticker := time.NewTicker(4 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-stopAction:
				return
			case <-ticker.C:
				message.NewSendChatAction(actionPayload)
			}
		}
	}()

	defer close(stopAction)

	// Try to download media using smart downloader
	isPrivate := (chatTypePrivate == origChat.Type)
	userID := int64(origMessage.From.Id)
	requester := services.DownloadRequester{ChatID: origChat.Id, UserID: userID, IsPrivate: isPrivate}
	background := context.Background()
	// An Instagram /share/ link is resolved once, so the chain and the gated and
	// reel-video steps all get the post URL.
	mediaURL := services.ResolveInstagramShareURL(background, url)
	mediaInfos, err := downloader.DownloadMedia(mediaURL, requester)

	// An Instagram post gated by its author may still be fetched through the
	// paid provider, within the special-download limit.
	if err != nil {
		mediaInfos, err = downloader.FetchGatedPost(mediaURL, err, requester)
	}

	// So may the video of a reel the free methods got only the cover of.
	if err == nil {
		reelMedia, reelDenial := downloader.FetchReelVideo(mediaURL, mediaInfos, requester)
		appendReelDenialNote(reelMedia, reelDenial)
		mediaInfos = reelMedia
	}

	if err != nil {
		log.Printf("Failed to download media from %s: %v", url, err)

		// Skip error notifications for platforms that commonly fail (silently fail)
		if isQuietFailurePlatform(url) == true {
			platformName := "Reddit"
			if strings.Contains(url, "reddit.com") {
				platformName = "Reddit"
			} else if strings.Contains(url, "facebook.com") {
				platformName = "Facebook"
			} else if strings.Contains(url, "9gag.com") {
				platformName = "9GAG"
			}

			// Reddit: fall back to a vxreddit fixed link instead of full
			// silence, so the chat still gets a working preview when vxreddit
			// and yt-dlp both fail.
			if strings.Contains(url, "reddit.com") {
				fixedUrl := getFixedUrl(url)

				if fixedUrl != "" {
					log.Printf("📎 Falling back to fixed link for %s", url)
					fixedLinkMsg := payload.TgPlSendMessage{
						ChatId:              origChat.Id,
						ParseMode:           payload.ParseModeHTML,
						Text:                fixedUrl,
						ReplyToMessageId:    origMessage.MessageId,
						DisableNotification: true,
					}
					response := message.NewSendMessage(fixedLinkMsg)
					services.LogTelegramMessage(origChat.Id, "fixed-link-fallback", response != nil, "")
					return
				}
			}

			log.Printf("🤐 Skipping error notification for %s link", platformName)
			services.LogTelegramMessage(origChat.Id, "error-skipped", false, "")
			return
		}

		// Instagram posts gated by their author can't be fetched logged out, and a
		// fixed link can't show them either: explain instead.
		if replyInstagramGate(err, origMessage, origChat) == true {
			return
		}

		// Threads doesn't show the post logged out, and a fixed link can't
		// show it either: explain instead.
		if replyThreadsUnavailable(err, origMessage, origChat) == true {
			return
		}

		// The special-download limit refused a Short or a Story: say why
		// instead of a generic error or a fixed link.
		if replySpecialDownloadDenied(err, origMessage, origChat) == true {
			return
		}

		// The paid service's monthly budget ran out (Stories, a Shorts
		// fallback): say so instead of a generic error or a fixed link.
		if replyPaidBudgetPaused(err, origMessage, origChat) == true {
			return
		}

		// For Instagram videos, we already tried fixed link first, so don't fallback
		// For other platforms (TikTok, Twitter) that didn't try fixed link first, fallback
		if !strings.Contains(url, "instagram.com") || (!strings.Contains(url, "/reel/") && !strings.Contains(url, "/tv/")) {
			fixedUrl := getFixedUrl(url)
			if fixedUrl != "" {
				log.Printf("📎 Falling back to fixed link for %s", url)
				fixedLinkMsg := payload.TgPlSendMessage{
					ChatId:              origChat.Id,
					ParseMode:           payload.ParseModeHTML,
					Text:                fixedUrl,
					ReplyToMessageId:    origMessage.MessageId,
					DisableNotification: true,
				}
				response := message.NewSendMessage(fixedLinkMsg)
				services.LogTelegramMessage(origChat.Id, "fixed-link-fallback", response != nil, "")
				return
			}
		}

		// Send error message for other platforms
		errorText := getErrorMessage(url)
		if errorText != "" {
			errorMsg := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				Text:                errorText,
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
				ReplyMarkup:         reportFailedMarkup(),
			}
			response := message.NewSendMessage(errorMsg)
			services.LogTelegramMessage(origChat.Id, "error", response != nil, "")
		}
		return
	}

	// Check if this is a fixed link response (text-only with no filename)
	if len(mediaInfos) == 1 && mediaInfos[0].Type == "text" && mediaInfos[0].Filename == "" {
		sendTextPost(mediaInfos[0], origChat, origMessage, url)
		return
	}

	// A post whose text comes before its media (a 9GAG article) gets the text
	// as its own message first, then the media below.
	mediaInfos = sendLeadingText(mediaInfos, origChat, origMessage, url)

	// GIFs go out as animations (a photo would be a still frame); photos are
	// kept within sendPhoto's limits (shrunk, or sent as documents).
	mediaInfos = services.PrepareAnimations(mediaInfos)
	services.PreparePhotos(mediaInfos)

	// Skip confirmation message - send media directly for better UX

	// Group photos and send them together, send other media individually
	log.Printf("Downloaded %d media files from %s", len(mediaInfos), url)

	// Debug: Log all media items
	for i, media := range mediaInfos {
		captionPreview := media.Caption
		if len(captionPreview) > 50 {
			captionPreview = captionPreview[:50] + "..."
		}
		log.Printf("🔍 [DEBUG] Media %d: Type=%s, URL=%s, Caption=%s, Filename=%s",
			i+1, media.Type, media.URL, captionPreview, media.Filename)
	}

	// Photos and videos of one post go out as albums (up to 10 items each) in
	// post order; whatever can't go into an album is sent below as before.
	mediaInfos = sendMixedAlbums(mediaInfos, origChat, origMessage, url, downloader)

	// A post with an animation goes out in post order: albums between the
	// animations, each animation on its own.
	mediaInfos = sendAnimatedPostInOrder(mediaInfos, origChat, origMessage, url, downloader)

	// Separate photos from other media types
	var photos []*services.MediaInfo
	var otherMedia []*services.MediaInfo

	for _, mediaInfo := range mediaInfos {
		if mediaInfo.Type == "photo" {
			// Check if file exists before adding to photos group
			if _, err := os.Stat(mediaInfo.Filename); os.IsNotExist(err) {
				log.Printf("Error: Photo file does not exist: %s", mediaInfo.Filename)
				continue
			}
			photos = append(photos, mediaInfo)
		} else {
			otherMedia = append(otherMedia, mediaInfo)
		}
	}

	// For TikTok slideshows, ensure only the first photo has the generic caption
	if strings.Contains(url, "tiktok.com") && len(photos) > 1 {
		for i := 1; i < len(photos); i++ {
			// Clear caption for subsequent photos if it's the generic "Downloaded from TikTok"
			if photos[i].Caption == "Downloaded from TikTok" {
				photos[i].Caption = ""
			}
		}
	}

	// Send photos as a media group if there are multiple photos
	if len(photos) > 1 {
		log.Printf("Sending %d photos as media group", len(photos))
		err := sendMediaAsGroup(photos, origChat, origMessage, url)
		if err != nil {
			log.Printf("Failed to send photos as media group: %v", err)
			// Fallback: send photos individually
			log.Printf("Fallback: sending photos individually")
			for i, photoInfo := range photos {
				log.Printf("Sending photo %d/%d: %s", i+1, len(photos), photoInfo.Filename)
				err := sendMediaFile(photoInfo, origChat, origMessage, url, false)
				if err != nil {
					log.Printf("Failed to send photo file %s: %v", photoInfo.Filename, err)
				} else {
					log.Printf("Successfully sent photo file: %s", photoInfo.Filename)
				}
				downloader.CleanupFile(photoInfo.Filename)
			}
		} else {
			log.Printf("Successfully sent %d photos as media group", len(photos))
			// Clean up all photo files after successful sending
			for _, photoInfo := range photos {
				downloader.CleanupFile(photoInfo.Filename)
			}
		}
	} else if len(photos) == 1 {
		// Send single photo normally
		log.Printf("Sending single photo: %s", photos[0].Filename)
		isWholePost := (len(otherMedia) == 0)
		err := sendMediaFile(photos[0], origChat, origMessage, url, isWholePost)
		if err != nil {
			log.Printf("Failed to send photo file %s: %v", photos[0].Filename, err)
		} else {
			log.Printf("Successfully sent photo file: %s", photos[0].Filename)
		}
		downloader.CleanupFile(photos[0].Filename)
	}

	// Send other media types individually
	for i, mediaInfo := range otherMedia {
		log.Printf("Sending media file %d/%d: %s (type: %s)", i+1, len(otherMedia), mediaInfo.Filename, mediaInfo.Type)

		// Check if file exists before sending (skip for text-only content)
		if mediaInfo.Type != "text" {
			if _, err := os.Stat(mediaInfo.Filename); os.IsNotExist(err) {
				log.Printf("Error: File does not exist: %s", mediaInfo.Filename)
				continue
			}
		}

		isWholePost := ((len(photos) == 0) && (len(otherMedia) == 1))
		err := sendMediaFile(mediaInfo, origChat, origMessage, url, isWholePost)
		if err != nil {
			log.Printf("Failed to send media file %s: %v", mediaInfo.Filename, err)
			sendAsDocumentFallback(mediaInfo, origChat, origMessage, url)
			downloader.CleanupFile(mediaInfo.Filename)
		} else {
			log.Printf("Successfully sent media file: %s", mediaInfo.Filename)
			// Clean up the file after successful sending
			downloader.CleanupFile(mediaInfo.Filename)
		}
	}
}

// sendTextPost sends a text item (a text post or a fixed link) as an HTML
// message with the original link appended. The web page preview is off for
// extracted text (e.g. Reddit text posts) and on for a fixed link, whose
// preview IS the content.
func sendTextPost(item *services.MediaInfo, origChat *response.TgChat, origMessage *response.TgMessage, url string) {
	originalLink := services.FormatOriginalLink(url)
	textWithURL := fmt.Sprintf("%s%s", item.Caption, originalLink)
	trimmed := strings.TrimSpace(item.Caption)
	isFixedLink := strings.HasPrefix(trimmed, "http")
	textPayload := payload.TgPlSendMessage{
		ChatId:                origChat.Id,
		ParseMode:             payload.ParseModeHTML,
		Text:                  textWithURL,
		ReplyToMessageId:      origMessage.MessageId,
		DisableNotification:   true,
		DisableWebPagePreview: (isFixedLink == false),
	}
	sent := message.NewSendMessage(textPayload)
	services.LogTelegramMessage(origChat.Id, "fixed-link", (sent != nil), "")
}

// sendLeadingText sends the text item that opens a post with media after it
// (see sendTextPost) and returns the media; other lists come back as they
// are.
func sendLeadingText(mediaInfos []*services.MediaInfo, origChat *response.TgChat, origMessage *response.TgMessage, url string) []*services.MediaInfo {
	result := mediaInfos
	hasLeadingText := (len(mediaInfos) > 1) && (isTextItem(mediaInfos[0]) == true)

	if hasLeadingText == true {
		sendTextPost(mediaInfos[0], origChat, origMessage, url)
		result = mediaInfos[1:]
	}

	return result
}

// isTextItem reports a text item without a file.
func isTextItem(item *services.MediaInfo) bool {
	result := (services.MediaTypeText == item.Type) && (item.Filename == "")

	return result
}

// isQuietFailurePlatform reports links whose failures get no error reply
// (Reddit, Facebook, 9GAG). Threads is excluded first: its usernames may
// contain these domains (e.g. "@news.facebook.com").
func isQuietFailurePlatform(url string) bool {
	isThreads := services.IsThreadsURL(url)
	isQuiet := strings.Contains(url, "reddit.com") || strings.Contains(url, "facebook.com") || strings.Contains(url, "9gag.com")
	result := (isThreads == false) && (isQuiet == true)

	return result
}

// detectPlatformFromUrl detects the social media platform from URL
func detectPlatformFromUrl(url string) string {
	result := services.ThreadsPlatform
	isThreads := services.IsThreadsURL(url)

	if isThreads == false {
		result = detectOtherPlatformFromUrl(url)
	}

	return result
}

// detectOtherPlatformFromUrl detects the platforms other than Threads ("" for none).
func detectOtherPlatformFromUrl(url string) string {
	result := ""

	switch {
	case services.IsInstagramLikeURL(url):
		result = settings.PlatformInstagram
	case (strings.Contains(url, "tiktok.com") || strings.Contains(url, "tiktxk.com")):
		result = settings.PlatformTikTok
	case services.IsTwitterURL(url):
		result = settings.PlatformTwitter
	case (strings.Contains(url, "youtube.com") || strings.Contains(url, "youtu.be")):
		result = settings.PlatformYouTube
	case strings.Contains(url, "reddit.com"):
		result = settings.PlatformReddit
	case strings.Contains(url, "facebook.com"):
		result = settings.PlatformFacebook
	case strings.Contains(url, "9gag.com"):
		result = settings.Platform9GAG
	}

	return result
}

// extractAuthorInfo extracts only author information from caption, removing main content
func extractAuthorInfo(fullCaption, platform string) string {
	result := ""
	isThreads := (services.ThreadsPlatform == platform)

	if isThreads == true {
		result = threadsAuthorInfo(fullCaption)
	}

	if isThreads == false {
		result = extractOtherAuthorInfo(fullCaption, platform)
	}

	return result
}

// minimalCaption is the caption sent while descriptions are off: the author
// line, then the notes the bot added (limit, bonus, cover).
func minimalCaption(item *services.MediaInfo, platform string) string {
	body := services.CaptionWithoutNotes(item)
	authorLine := extractAuthorInfo(body, platform)
	result := services.CaptionWithNotes(authorLine, item.Notes)

	return result
}

// threadsAuthorFallback is the author line when a Threads caption has none.
const threadsAuthorFallback = "🧵 Threads"

// threadsAuthorInfo returns the author line (a profile link) of a Threads
// caption.
func threadsAuthorInfo(fullCaption string) string {
	result := threadsAuthorFallback
	lines := strings.Split(fullCaption, "\n")
	isFound := false

	for _, line := range lines {
		if (isFound == false) && (isAuthorLine(line) == true) {
			result = strings.TrimSpace(line)
			isFound = true
		}
	}

	return result
}

// socialMediaAuthorFallback is the author line of a platform without a label.
const socialMediaAuthorFallback = "📱 Social Media"

// authorLineMaxLength is the length under which a caption line can be an
// author line.
const authorLineMaxLength = 100

// extractOtherAuthorInfo extracts the author line of the other platforms,
// else the platform's emoji and name.
func extractOtherAuthorInfo(fullCaption, platform string) string {
	result := ""

	if fullCaption != "" {
		lines := strings.Split(fullCaption, "\n")
		result = platformAuthorLine(lines, platform)
	}

	return result
}

// platformAuthorLine finds the author line of a platform's caption lines.
func platformAuthorLine(lines []string, platform string) string {
	result := ""

	switch platform {
	case settings.PlatformTwitter:
		result = twitterAuthorLine(lines)
	case settings.PlatformInstagram, settings.PlatformTikTok:
		result = firstMatchingLine(lines, isAuthorLine)
	case settings.PlatformYouTube:
		result = shortFirstLine(lines)
	case settings.PlatformReddit:
		result = firstMatchingLine(lines, isRedditAuthorLine)
	}

	if result == "" {
		result = platformLabelLine(platform)
	}

	return result
}

// twitterAuthorLine is the first line with an @username, else a short first line.
func twitterAuthorLine(lines []string) string {
	result := firstMatchingLine(lines, isTwitterAuthorLine)

	if result == "" {
		result = shortFirstLine(lines)
	}

	return result
}

// isTwitterAuthorLine reports whether a line holds a tweet's @username.
func isTwitterAuthorLine(line string) bool {
	isShort := (len(line) < authorLineMaxLength)
	result := strings.Contains(line, "@") && (strings.Contains(line, "👤") || isShort)

	return result
}

// isRedditAuthorLine reports whether a line holds the subreddit or author.
func isRedditAuthorLine(line string) bool {
	hasName := (strings.Contains(line, "r/") || strings.Contains(line, "u/"))
	result := hasName && (len(line) < authorLineMaxLength)

	return result
}

// firstMatchingLine returns the first line matching, trimmed, or "".
func firstMatchingLine(lines []string, matches func(string) bool) string {
	result := ""
	isFound := false

	for _, line := range lines {
		if (isFound == false) && (matches(line) == true) {
			result = strings.TrimSpace(line)
			isFound = true
		}
	}

	return result
}

// shortFirstLine returns the first line, trimmed, when it is short enough to
// be an author line, else "".
func shortFirstLine(lines []string) string {
	result := ""

	if (len(lines) > 0) && (len(lines[0]) < authorLineMaxLength) {
		result = strings.TrimSpace(lines[0])
	}

	return result
}

// sendMediaFile sends one media item; isWholePost marks the post's only
// item, which may carry the report and support buttons (see postButtonsMarkup).
func sendMediaFile(mediaInfo *services.MediaInfo, origChat *response.TgChat, origMessage *response.TgMessage, url string, isWholePost bool) error {
	log.Printf("Sending media to chat ID: %d", origChat.Id)
	postMarkup := postButtonsMarkup(origChat, isWholePost)

	// Captions are sent with ParseModeHTML: entities (&amp;/&lt;) render
	// correctly as-is, while unescaping them here would produce raw '<'/'&'
	// that Telegram rejects with a 400.
	caption := mediaInfo.Caption

	// Check description settings and filter caption if needed
	platform := detectPlatformFromUrl(url)
	if platform != "" && !services.IsDescriptionEnabledForChat(origChat.Id, platform) {
		log.Printf("📝 Descriptions disabled for %s in chat %d, using minimal caption", platform, origChat.Id)
		// Keep only author info and the bot's notes, remove the main description
		caption = minimalCaption(mediaInfo, platform)
	}

	// For Twitter/X posts, handle long text intelligently
	if (strings.Contains(mediaInfo.URL, "twitter.com") || strings.Contains(mediaInfo.URL, "x.com")) &&
		len(caption) > 1024 && mediaInfo.Type != "text" {
		log.Printf("🐦 Twitter post exceeds Telegram limit (%d chars), sending text and media separately", len(caption))

		// Extract URL link from caption (it's at the end after "\n\n<a href=")
		textPart := caption
		urlPart := ""
		if idx := strings.LastIndex(caption, "\n\n<a href="); idx != -1 {
			textPart = caption[:idx]
			urlPart = caption[idx:]
		}

		// Send text first (only if it's not a generic message) with reply and silent notification
		if textPart != "Downloaded from Twitter/X" && textPart != "Downloaded from Twitter" && textPart != "" {
			textPayload := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				Text:                textPart,
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
			}
			message.NewSendMessage(textPayload)
			log.Printf("✅ Sent Twitter text content separately")
		}

		// Send media with just the URL as caption
		caption = strings.TrimPrefix(urlPart, "\n\n")
	} else {
		// Normal handling - limit caption length to Telegram's 1024 character limit
		if len(caption) > 1024 {
			caption = caption[:1021] + "..."
		}
	}

	// The outcome of the media types that report it (animation, document).
	var sendErr error

	switch mediaInfo.Type {
	case "text":
		// Send text-only content as a message with reply and silent notification
		textPayload := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                mediaInfo.Caption,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
			ReplyMarkup:         postMarkup,
		}
		message.NewSendMessage(textPayload)
		// Note: NewSendMessage automatically sends the message

	case "photo":
		photoPayload := payload.TgPlSendPhoto{
			ChatId:              origChat.Id,
			Photo:               "photo.jpg", // Simple filename for multipart upload
			Caption:             caption,
			ParseMode:           payload.ParseModeHTML,
			FilePath:            mediaInfo.Filename,
			HasSpoiler:          mediaInfo.Spoiler,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
			ReplyMarkup:         postMarkup,
		}
		response := message.NewSendPhoto(photoPayload)
		// Check if the photo was sent successfully
		if response.ResponsePayload != nil && response.ResponsePayload.MessageId != 0 {
			log.Printf("✅ Photo sent successfully! Message ID: %d", response.ResponsePayload.MessageId)

			// Track photo send
			trackMediaSent(int64(origMessage.From.Id), origMessage.From.Username, origChat.Id, origChat.Title, url, "photo")
		} else {
			log.Printf("❌ Photo sending failed or no response received")
			log.Printf("Response details: %+v", response)
			return fmt.Errorf("failed to send photo")
		}

	case "video":
		finalVideoPath := mediaInfo.Filename

		// Check if this is a WebM file that needs conversion
		if strings.HasSuffix(strings.ToLower(mediaInfo.Filename), ".webm") {
			log.Printf("🎬 WebM video detected, attempting conversion to MP4")

			// Initialize video converter with proper working directory
			workingDir, _ := os.Getwd()
			videoConverter := services.NewVideoConverter(workingDir, os.TempDir())

			if videoConverter.IsAvailable() {
				// Try to convert WebM to MP4
				convertedPath, err := videoConverter.ConvertWebMToMP4(mediaInfo.Filename)
				if err != nil {
					log.Printf("❌ WebM conversion failed: %v, falling back to document", err)

					// Fallback: send as document
					documentPayload := payload.TgPlSendDocument{
						ChatId:              origChat.Id,
						Document:            "video.webm",
						Caption:             fmt.Sprintf("🎥 Video (WebM format - conversion failed)\n\n%s", caption),
						ParseMode:           payload.ParseModeHTML,
						FilePath:            mediaInfo.Filename,
						ReplyToMessageId:    origMessage.MessageId,
						DisableNotification: true,
						ReplyMarkup:         postMarkup,
					}
					message.NewSendDocument(documentPayload)

					// Track document send
					trackMediaSent(int64(origMessage.From.Id), origMessage.From.Username, origChat.Id, origChat.Title, url, "document")

					return nil
				} else {
					log.Printf("✅ Successfully converted WebM to MP4: %s", convertedPath)
					finalVideoPath = convertedPath

					// Clean up original WebM file after successful conversion
					defer func() {
						if err := os.Remove(mediaInfo.Filename); err != nil {
							log.Printf("⚠️ Failed to cleanup original WebM file: %v", err)
						}
						// Clean up converted MP4 file after sending
						defer func() {
							if err := os.Remove(convertedPath); err != nil {
								log.Printf("⚠️ Failed to cleanup converted MP4 file: %v", err)
							}
						}()
					}()
				}
			} else {
				log.Printf("⚠️ ffmpeg not available, sending WebM as document")

				// Fallback: send as document
				documentPayload := payload.TgPlSendDocument{
					ChatId:              origChat.Id,
					Document:            "video.webm",
					Caption:             fmt.Sprintf("🎥 Video (WebM format)\n\n%s", caption),
					ParseMode:           payload.ParseModeHTML,
					FilePath:            mediaInfo.Filename,
					ReplyToMessageId:    origMessage.MessageId,
					DisableNotification: true,
					ReplyMarkup:         postMarkup,
				}
				message.NewSendDocument(documentPayload)

				// Track document send
				trackMediaSent(int64(origMessage.From.Id), origMessage.From.Username, origChat.Id, origChat.Title, url, "document")

				return nil
			}
		}

		// Send as video (either original MP4 or converted from WebM) with reply and silent notification
		videoPayload := payload.TgPlSendVideo{
			ChatId:              origChat.Id,
			Video:               "video.mp4", // Simple filename for multipart upload
			Caption:             caption,
			ParseMode:           payload.ParseModeHTML,
			FilePath:            finalVideoPath,
			HasSpoiler:          mediaInfo.Spoiler,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
			ReplyMarkup:         postMarkup,
		}
		message.NewSendVideo(videoPayload)
		// Note: NewSendVideo automatically sends the message

		// Track video send
		trackMediaSent(int64(origMessage.From.Id), origMessage.From.Username, origChat.Id, origChat.Title, url, "video")

	case services.MediaTypeAnimation:
		sendErr = sendAnimationFile(mediaInfo, caption, postMarkup, origChat, origMessage, url)

	case services.MediaTypeDocument:
		sendErr = sendDocumentFile(mediaInfo, caption, postMarkup, origChat, origMessage, url)

	default:
		// Determine the document type for better user experience
		var documentName string
		var enhancedCaption string

		if strings.HasSuffix(strings.ToLower(mediaInfo.Filename), ".webm") {
			documentName = "video.webm"
			enhancedCaption = fmt.Sprintf("🎥 Video (WebM format)\n\n%s", caption)
			log.Printf("📹 Sending WebM video as document for better compatibility")
		} else {
			documentName = "document.bin"
			enhancedCaption = caption
		}

		documentPayload := payload.TgPlSendDocument{
			ChatId:              origChat.Id,
			Document:            documentName,
			Caption:             enhancedCaption,
			ParseMode:           payload.ParseModeHTML,
			FilePath:            mediaInfo.Filename,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
			ReplyMarkup:         postMarkup,
		}
		message.NewSendDocument(documentPayload)
		// Note: NewSendDocument automatically sends the message
	}

	return sendErr
}

func getFixedUrl(url string) string {
	result := ""
	isThreads := services.IsThreadsURL(url)

	// Threads first, by host: the vxthreads mirror.
	if isThreads == true {
		result = services.BuildThreadsFixedURL(url)
	}

	if isThreads == false {
		result = getOtherFixedUrl(url)
	}

	return result
}

// getOtherFixedUrl returns the fixed link of the platforms other than Threads.
func getOtherFixedUrl(url string) string {
	// Instagram
	if strings.Contains(url, "instagram.com") {
		domain := config.GetInstagramService() + ".com"
		result := strings.Replace(url, "https://www.instagram.com", "https://"+domain, 1)
		return strings.Replace(result, "https://instagram.com", "https://"+domain, 1)
	}

	// TikTok
	if strings.Contains(url, "tiktok.com") {
		return strings.Replace(url, "tiktok.com", "tiktxk.com", 1)
	}

	// Reddit
	if strings.Contains(url, "reddit.com") {
		return buildVxRedditURL(url)
	}

	// Twitter/X
	if strings.Contains(url, "twitter.com") {
		return strings.Replace(url, "twitter.com", "fixupx.com", 1)
	}
	if strings.Contains(url, "x.com") {
		return strings.Replace(url, "x.com", "fixupx.com", 1)
	}

	// YouTube doesn't have fixed link services
	// Return empty string to trigger fallback message

	return ""
}

// buildVxRedditURL rewrites any reddit.com URL (www/old/m/np subdomains and /s/
// share links included) to its vxreddit.com equivalent, whose Telegram preview
// renders the post content.
func buildVxRedditURL(originalURL string) string {
	result := ""

	parsed, err := url.Parse(originalURL)

	if err != nil {
		return result
	}

	parsed.Host = "www.vxreddit.com"
	result = parsed.String()

	return result
}

// instagramGatedLogType is the Telegram message log key of a gated-post reply.
const instagramGatedLogType = "instagram-gated"

// threadsUnavailableLogType is the Telegram message log key of the reply to an
// unavailable Threads post.
const threadsUnavailableLogType = "threads-unavailable"

// gatedAllowanceUsedHint is appended when a private user's monthly allowance of
// special downloads is used up.
const gatedAllowanceUsedHint = "You've used all your free special downloads for this month."

// gatedChatCapReachedHint is appended when a group's monthly cap of special
// downloads is used up.
const gatedChatCapReachedHint = "This chat has used all its special downloads for this month."

// gatedGlobalCapReachedHint is appended when the bot-wide monthly cap is used up.
const gatedGlobalCapReachedHint = "The bot has used all its special downloads for this month."

// paidBudgetPausedText says the paid service is paused for the month and
// why; it answers every special download that needs the paid service.
const paidBudgetPausedText = "⏸ The bot's monthly budget for the paid service is used up for now, so special downloads that need it are paused. Please try again later: at the latest it resets next month. The developer pays for it; with more support (/donate) the limits can go up."

// gatedChatOffHint is appended when the owner turned special downloads off here.
const gatedChatOffHint = "Special downloads are turned off in this chat."

// gatedUserBlockedHint is appended when the user's allowance is 0.
const gatedUserBlockedHint = "Special downloads are turned off for you."

// regularLinksNoteText ends every refusal or pause of special downloads: they
// never block the free ones.
const regularLinksNoteText = "✅ Other links (most posts and videos) aren't special downloads and still download as usual."

// specialDownloadDeniedLeadText opens the reply to a special download the
// limit refused.
const specialDownloadDeniedLeadText = "💎 This link is a special download: fetching it costs the developer, so it counts toward a monthly limit (see /info)."

// Telegram message log keys of the limit and budget replies.
const (
	specialDownloadDeniedLogType = "special-download-denied"
	paidBudgetPausedLogType      = "paid-budget-paused"
)

// specialDownloadDenialHints maps a limit refusal (and a budget pause) to its hint.
var specialDownloadDenialHints = map[services.GatedFetchDenial]string{
	services.GatedFetchDeniedUserCap: gatedAllowanceUsedHint,
	services.GatedFetchDeniedChatCap: gatedChatCapReachedHint,
	services.GatedFetchDeniedGlobal:  gatedGlobalCapReachedHint,
	services.GatedFetchDeniedChatOff: gatedChatOffHint,
	services.GatedFetchDeniedBlocked: gatedUserBlockedHint,
	services.GatedFetchDeniedBudget:  paidBudgetPausedText,
}

// specialDownloadDenialText is the hint plus the /donate or /boost line; "" for no hint.
func specialDownloadDenialText(denial services.GatedFetchDenial) string {
	result := specialDownloadDenialHints[denial]
	isStarsEnabled := config.IsStarsSupportEnabled()
	supportHint := supportGatedHint(denial, isStarsEnabled)

	if (result != "") && (supportHint != "") {
		result = fmt.Sprintf("%s\n%s", result, supportHint)
	}

	return result
}

// specialDownloadDeniedText is the full limit message: the lead and the hint,
// or the budget-paused text alone, then the regular links note.
func specialDownloadDeniedText(denial services.GatedFetchDenial) string {
	hint := specialDownloadDenialText(denial)
	text := fmt.Sprintf("%s\n\n%s", specialDownloadDeniedLeadText, hint)

	if denial == services.GatedFetchDeniedBudget {
		text = paidBudgetPausedText
	}

	result := withRegularLinksNote(text)

	return result
}

// withRegularLinksNote ends a refusal or pause of special downloads with the
// note that regular links still work.
func withRegularLinksNote(text string) string {
	result := fmt.Sprintf("%s\n\n%s", text, regularLinksNoteText)

	return result
}

// specialDownloadRefusalOf returns the limit refusal behind a download error
// that isn't a gated post; "" for any other error.
func specialDownloadRefusalOf(downloadErr error) services.GatedFetchDenial {
	result := services.GatedFetchAllowed
	var deniedErr *services.GatedFetchDeniedError
	var gatedErr *services.InstagramGatedError
	isDenied := errors.As(downloadErr, &deniedErr)
	isGated := errors.As(downloadErr, &gatedErr)
	isRefusal := (isDenied == true) && (isGated == false) && (services.IsSpecialDownloadRefusal(deniedErr.Denial) == true)

	if isRefusal == true {
		result = deniedErr.Denial
	}

	return result
}

// replySpecialDownloadDenied answers a Short or Story the limit refused and
// reports whether the reply was sent.
func replySpecialDownloadDenied(downloadErr error, origMessage *response.TgMessage, origChat *response.TgChat) bool {
	result := false
	denial := specialDownloadRefusalOf(downloadErr)

	if denial != services.GatedFetchAllowed {
		log.Printf("💎 Special download refused (%s) in chat %d", denial, origChat.Id)

		deniedMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                specialDownloadDeniedText(denial),
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		sent := message.NewSendMessage(deniedMsg)
		result = (sent != nil)
		services.LogTelegramMessage(origChat.Id, specialDownloadDeniedLogType, result, "")
	}

	return result
}

// appendReelDenialNote adds the limit message under a reel cover the limit
// refused or the paused budget stopped.
func appendReelDenialNote(media []*services.MediaInfo, denial services.GatedFetchDenial) {
	isRefusal := services.IsSpecialDownloadRefusal(denial)
	isBudget := (denial == services.GatedFetchDeniedBudget)
	isNoted := ((isRefusal == true) || (isBudget == true)) && (len(media) == 1)

	if isNoted == true {
		cover := media[0]
		deniedText := specialDownloadDeniedText(denial)
		note := reelDenialNote(cover, deniedText)
		services.AppendCaptionNote(cover, note)
	}
}

// reelDenialNote takes the cover note off the cover's caption and returns it
// with the limit message under it, so a caption cut to fit never drops it.
func reelDenialNote(cover *services.MediaInfo, deniedText string) string {
	result := deniedText
	hasCoverNote := services.DropCaptionNote(cover, services.ReelCoverNote)

	if hasCoverNote == true {
		result = fmt.Sprintf("%s\n\n%s", services.ReelCoverNote, deniedText)
	}

	return result
}

// replyInstagramGate replies to an Instagram link whose author limited its
// audience (e.g. "People under 15 can't see this content") with an explanation.
// It reports whether that reply was sent, so a failed send keeps the fallbacks.
func replyInstagramGate(downloadErr error, origMessage *response.TgMessage, origChat *response.TgChat) bool {
	result := false
	var gatedErr *services.InstagramGatedError
	isGated := errors.As(downloadErr, &gatedErr)

	if isGated == true {
		log.Printf("🔞 Instagram post gated by its author: %s", gatedErr.Gate.Title)

		gateMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                instagramGateReplyText(downloadErr, gatedErr.Gate),
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		sent := message.NewSendMessage(gateMsg)
		result = (sent != nil)
		services.LogTelegramMessage(origChat.Id, instagramGatedLogType, result, "")
	}

	return result
}

// replyThreadsUnavailable explains a Threads post that Threads does not show
// to logged-out viewers; it reports whether the reply was sent.
func replyThreadsUnavailable(downloadErr error, origMessage *response.TgMessage, origChat *response.TgChat) bool {
	result := false
	isUnavailable := errors.Is(downloadErr, services.ErrThreadsPostUnavailable)

	if isUnavailable == true {
		log.Printf("🔒 Threads post not available logged out: %v", downloadErr)

		unavailableMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                services.ThreadsUnavailableMessage,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		sent := message.NewSendMessage(unavailableMsg)
		result = (sent != nil)
		services.LogTelegramMessage(origChat.Id, threadsUnavailableLogType, result, "")
	}

	return result
}

// isAuthorLine reports whether a caption line is the author line: a short
// line with an @mention, or a profile link of any length.
func isAuthorLine(line string) bool {
	hasMention := strings.Contains(line, "@")
	isShort := (len(line) < 50)
	isProfileLink := services.IsProfileMentionLine(line)
	result := (hasMention == true) && ((isShort == true) || (isProfileLink == true))

	return result
}

// instagramGateReplyText explains a gated post, adding the hint of the limit
// or budget that stopped the download.
func instagramGateReplyText(downloadErr error, gate services.InstagramGate) string {
	result := services.InstagramGateMessage(gate)
	var deniedErr *services.GatedFetchDeniedError
	isDenied := errors.As(downloadErr, &deniedErr)
	hint := ""

	if isDenied == true {
		hint = specialDownloadDenialText(deniedErr.Denial)
	}

	if hint != "" {
		hintText := withRegularLinksNote(hint)
		result = fmt.Sprintf("%s\n\n%s", result, hintText)
	}

	return result
}

// replyPaidBudgetPaused answers a download stopped by the paid service's
// monthly budget and reports whether the reply was sent.
func replyPaidBudgetPaused(downloadErr error, origMessage *response.TgMessage, origChat *response.TgChat) bool {
	result := false
	isBudgetError := services.IsPaidBudgetError(downloadErr)

	if isBudgetError == true {
		pausedText := withRegularLinksNote(paidBudgetPausedText)
		pausedMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                pausedText,
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		sent := message.NewSendMessage(pausedMsg)
		result = (sent != nil)
		services.LogTelegramMessage(origChat.Id, paidBudgetPausedLogType, result, "")
	}

	return result
}

func getErrorMessage(url string) string {
	if strings.Contains(url, "youtube.com") || strings.Contains(url, "youtu.be") {
		// Don't send YouTube error messages to Telegram
		return ""
	} else if strings.Contains(url, "instagram.com") {
		return "❌ Cannot download this Instagram video.\n\n" +
			"The content may be private, deleted, or the account might be restricted. " +
			"Instagram has strict anti-bot measures that sometimes prevent downloads."
	}

	return fmt.Sprintf("❌ Failed to download media from %s", url)
}

// isUpdateTooOld checks if an update is older than 1 minute
func isUpdateTooOld(update *response.TgUpdate) bool {
	if update.Message.Date == 0 {
		return false
	}

	updateTime := time.Unix(int64(update.Message.Date), 0)
	oneMinuteAgo := time.Now().Add(-1 * time.Minute)

	return updateTime.Before(oneMinuteAgo)
}

// cleanupOldUpdates removes processed update IDs older than 1 hour to prevent memory leaks
func cleanupOldUpdates() {
	updatesMutex.Lock()
	defer updatesMutex.Unlock()

	// Keep only the last 1000 update IDs to prevent unbounded memory growth
	if len(processedUpdates) > 1000 {
		log.Printf("🧹 Cleaning up old processed update IDs (current count: %d)", len(processedUpdates))

		// Clear the map and start fresh
		processedUpdates = make(map[int64]bool)

		log.Printf("✅ Cleaned up processed update IDs")
	}
}

// TwitterThread represents a detected Twitter thread
type TwitterThread struct {
	URLs     []string // Ordered list of Twitter URLs in the thread
	Username string   // Twitter username (same for all tweets in thread)
	TweetIDs []int64  // Ordered list of tweet IDs
}

// detectTwitterThreads analyzes a list of URLs and detects Twitter threads
func detectTwitterThreads(urls []string) []TwitterThread {
	// Regex to extract Twitter/X URLs and parse them
	twitterRegex := regexp.MustCompile(`https?://(twitter|x)\.com/([^/]+)/status/(\d+)`)

	// Map to group tweets by username
	tweetsByUser := make(map[string][]TwitterTweet)

	// Parse all Twitter URLs
	for _, url := range urls {
		matches := twitterRegex.FindStringSubmatch(url)
		if len(matches) >= 4 {
			username := matches[2]
			tweetIDStr := matches[3]
			tweetID, err := strconv.ParseInt(tweetIDStr, 10, 64)
			if err != nil {
				continue
			}

			tweet := TwitterTweet{
				URL:      url,
				TweetID:  tweetID,
				Username: username,
			}

			tweetsByUser[username] = append(tweetsByUser[username], tweet)
		}
	}

	var threads []TwitterThread

	// Check each user's tweets for thread patterns
	for username, tweets := range tweetsByUser {
		if len(tweets) < 2 {
			continue // Need at least 2 tweets for a thread
		}

		// Sort tweets by ID (chronological order)
		sort.Slice(tweets, func(i, j int) bool {
			return tweets[i].TweetID < tweets[j].TweetID
		})

		// Detect consecutive threads
		thread := TwitterThread{
			Username: username,
			URLs:     []string{tweets[0].URL},
			TweetIDs: []int64{tweets[0].TweetID},
		}

		for i := 1; i < len(tweets); i++ {
			// Check if this tweet could be part of the thread
			// Twitter IDs are roughly sequential, allow some gap but not too much
			idDiff := tweets[i].TweetID - tweets[i-1].TweetID

			if idDiff > 0 && idDiff < 10000000000 { // Reasonable gap for thread replies
				// Add to current thread
				thread.URLs = append(thread.URLs, tweets[i].URL)
				thread.TweetIDs = append(thread.TweetIDs, tweets[i].TweetID)
			} else {
				// Gap too large, finish current thread and start new one
				if len(thread.URLs) >= 2 {
					threads = append(threads, thread)
				}

				// Start new thread
				thread = TwitterThread{
					Username: username,
					URLs:     []string{tweets[i].URL},
					TweetIDs: []int64{tweets[i].TweetID},
				}
			}
		}

		// Add final thread if it has multiple tweets
		if len(thread.URLs) >= 2 {
			threads = append(threads, thread)
		}
	}

	return threads
}

// TwitterTweet represents a single tweet in potential thread detection
type TwitterTweet struct {
	URL      string
	TweetID  int64
	Username string
}

// processTwitterThread handles a detected Twitter thread
func processTwitterThread(thread TwitterThread, origChat *response.TgChat, origMessage *response.TgMessage, downloader *services.SmartDownloader) {
	log.Printf("🧵 [THREAD] Processing thread from @%s with %d tweets", thread.Username, len(thread.URLs))

	// Check if this is a content-based thread (pseudo-URLs with #thread-part-)
	isContentThread := len(thread.URLs) > 1 && strings.Contains(thread.URLs[1], "#thread-part-")

	if isContentThread {
		log.Printf("🧵 [CONTENT-THREAD] Detected content-based thread, extracting text parts")

		// Re-extract the thread content to get the actual text
		originalURL := thread.URLs[0]
		cliBrowser := services.NewCliBrowserExtractor(downloader.GetWorkingDir(), downloader.GetTempDir())
		html, err := cliBrowser.RenderPageForTwitterThread(originalURL)
		if err != nil {
			log.Printf("❌ [CONTENT-THREAD] Failed to re-render for content: %v", err)
			return
		}

		contentParts := parseTwitterThreadContent(html, thread.Username, "", originalURL)

		// Process the original tweet first (normal processing)
		log.Printf("🧵 [CONTENT-THREAD] Processing original tweet: %s", originalURL)
		processMediaDownload(originalURL, origChat, origMessage, downloader)

		// Then send additional content parts as text messages
		for i := 1; i < len(contentParts); i++ {
			time.Sleep(500 * time.Millisecond) // Delay between parts

			content := contentParts[i]
			log.Printf("🧵 [CONTENT-THREAD] Sending thread part %d: %.100s...", i, content.Caption)

			// Send as text message with proper formatting
			sendThreadTextMessage(content.Caption, origChat, origMessage)
		}

		log.Printf("🧵 [CONTENT-THREAD] Completed processing content thread from @%s", thread.Username)
	} else {
		// Standard URL-based thread processing
		for i, url := range thread.URLs {
			log.Printf("🧵 [URL-THREAD] Processing tweet %d/%d: %s", i+1, len(thread.URLs), url)
			processMediaDownload(url, origChat, origMessage, downloader)

			// Small delay between thread posts to maintain order
			if i < len(thread.URLs)-1 {
				time.Sleep(500 * time.Millisecond)
			}
		}

		log.Printf("🧵 [URL-THREAD] Completed processing thread from @%s", thread.Username)
	}
}

// sendThreadTextMessage sends a text-only message as part of a thread
func sendThreadTextMessage(text string, origChat *response.TgChat, origMessage *response.TgMessage) error {
	log.Printf("Sending thread text to chat ID: %d", origChat.Id)

	// Decode HTML entities
	cleanText := html.UnescapeString(text)

	// Limit text length to Telegram's message limit (4096 characters)
	if len(cleanText) > 4090 {
		cleanText = cleanText[:4087] + "..."
	}

	// Send text message with reply and silent notification
	textPayload := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		Text:                cleanText,
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	response := message.NewSendMessage(textPayload)
	if response == nil {
		log.Printf("❌ Failed to send thread text message")
		return fmt.Errorf("failed to send thread text message")
	}

	log.Printf("✅ Sent thread text message (%.100s...)", cleanText)
	return nil
}

// discoverTwitterThreads automatically finds follow-up tweets by fetching the original tweet's page
func discoverTwitterThreads(urls []string, downloader *services.SmartDownloader) []TwitterThread {
	// Regex to extract Twitter/X URLs
	twitterRegex := regexp.MustCompile(`https?://(twitter|x)\.com/([^/]+)/status/(\d+)`)

	var allThreads []TwitterThread

	for _, originalURL := range urls {
		matches := twitterRegex.FindStringSubmatch(originalURL)
		if len(matches) < 4 {
			continue // Not a Twitter URL
		}

		username := matches[2]
		originalTweetID := matches[3]

		log.Printf("🔍 [AUTO-THREAD] Checking for thread continuation from @%s (ID: %s)", username, originalTweetID)

		// Fetch the tweet page HTML using browser rendering (same as image extraction)
		followUpURLs, err := fetchTwitterThreadWithBrowser(originalURL, username, originalTweetID, downloader)
		if err != nil {
			log.Printf("❌ [AUTO-THREAD] Failed to fetch thread for %s: %v", originalURL, err)
			continue
		}

		if len(followUpURLs) == 0 {
			log.Printf("📄 [AUTO-THREAD] No follow-up tweets found for @%s", username)
			continue
		}

		// Create thread with original URL + discovered follow-ups
		allURLs := []string{originalURL}

		// Parse original tweet ID
		originalTweetIDInt, _ := strconv.ParseInt(originalTweetID, 10, 64)

		// Filter and sort follow-up URLs by tweet ID
		type tweetWithID struct {
			URL     string
			TweetID int64
		}

		var validFollowUps []tweetWithID
		for _, url := range followUpURLs {
			if urlMatches := twitterRegex.FindStringSubmatch(url); len(urlMatches) >= 4 {
				if tweetID, err := strconv.ParseInt(urlMatches[3], 10, 64); err == nil {
					// Only include tweets that come after the original (higher ID = newer)
					if tweetID > originalTweetIDInt {
						validFollowUps = append(validFollowUps, tweetWithID{URL: url, TweetID: tweetID})
					}
				}
			}
		}

		// Sort follow-ups by tweet ID (chronological order)
		sort.Slice(validFollowUps, func(i, j int) bool {
			return validFollowUps[i].TweetID < validFollowUps[j].TweetID
		})

		// Add sorted follow-ups to URLs
		for _, tweet := range validFollowUps {
			allURLs = append(allURLs, tweet.URL)
		}

		// Build tweet IDs array
		var tweetIDs []int64
		tweetIDs = append(tweetIDs, originalTweetIDInt)
		for _, tweet := range validFollowUps {
			tweetIDs = append(tweetIDs, tweet.TweetID)
		}

		thread := TwitterThread{
			URLs:     allURLs,
			Username: username,
			TweetIDs: tweetIDs,
		}

		log.Printf("✅ [AUTO-THREAD] Discovered thread from @%s with %d total tweets", username, len(allURLs))
		allThreads = append(allThreads, thread)
	}

	return allThreads
}

// fetchTwitterThreadWithBrowser uses the existing CLI browser to render Twitter and find thread URLs
func fetchTwitterThreadWithBrowser(tweetURL, authorUsername, originalTweetID string, downloader *services.SmartDownloader) ([]string, error) {
	log.Printf("🌐 [AUTO-THREAD] Using browser rendering for thread discovery")

	// Use the existing CLI browser extractor that's already integrated
	workingDir := downloader.GetWorkingDir()
	tempDir := downloader.GetTempDir()
	cliBrowser := services.NewCliBrowserExtractor(workingDir, tempDir)

	// Render the page using Chrome (same approach as Twitter image extraction)
	html, err := cliBrowser.RenderPageForTwitterThread(tweetURL)
	if err != nil {
		return nil, fmt.Errorf("browser rendering failed: %v", err)
	}

	log.Printf("🔍 [AUTO-THREAD] Browser rendered HTML: %d bytes", len(html))

	// Debug: Check if HTML contains the username at all
	usernameCount := strings.Count(html, authorUsername)
	log.Printf("🔍 [AUTO-THREAD] HTML contains username '%s' %d times", authorUsername, usernameCount)

	// Try both URL-based and content-based thread detection
	urls := parseTwitterThreadURLs(html, authorUsername, originalTweetID)

	// If no URLs found, try content-based approach
	if len(urls) == 0 {
		log.Printf("🔍 [AUTO-THREAD] No follow-up URLs found, trying content-based thread detection")
		contentParts := parseTwitterThreadContent(html, authorUsername, originalTweetID, tweetURL)
		if len(contentParts) > 1 { // More than just the original tweet
			log.Printf("✅ [AUTO-THREAD] Found %d thread content parts", len(contentParts))
			// Convert content parts to URLs (we'll process them as content later)
			for i := 1; i < len(contentParts); i++ { // Skip first part (original tweet)
				// Create pseudo-URLs to represent thread parts
				pseudoURL := fmt.Sprintf("%s#thread-part-%d", tweetURL, i)
				urls = append(urls, pseudoURL)
			}
		}
	}

	return urls, nil
}

// parseTwitterThreadContent extracts thread content from multiple tweetText elements
func parseTwitterThreadContent(html, authorUsername, originalTweetID, originalURL string) []services.MediaInfo {
	var threadItems []services.MediaInfo

	log.Printf("🔍 [AUTO-THREAD] Parsing tweetText elements for thread content from @%s", authorUsername)

	// Check if the tweet contains a thread indicator (👇 or "thread" text)
	hasThreadIndicator := strings.Contains(html, "👇") ||
		strings.Contains(strings.ToLower(html), "thread") ||
		strings.Contains(html, "Show this thread")

	if hasThreadIndicator {
		log.Printf("🧵 [AUTO-THREAD] Thread indicator found in HTML - this appears to be a thread")
	}

	// Pattern to find tweetText elements - handle nested content
	tweetTextPattern := regexp.MustCompile(`(?s)<div[^>]*data-testid="tweetText"[^>]*>(.*?)</div>`)

	// Also look for tweet containers that might contain thread parts
	tweetContainerPattern := regexp.MustCompile(`(?s)<article[^>]*data-testid="tweet"[^>]*>.*?</article>`)

	// Find all tweetText matches
	matches := tweetTextPattern.FindAllStringSubmatch(html, -1)
	containerMatches := tweetContainerPattern.FindAllString(html, -1)

	log.Printf("🔍 [AUTO-THREAD] Found %d tweetText elements and %d tweet containers in HTML", len(matches), len(containerMatches))

	for i, match := range matches {
		if len(match) >= 2 {
			rawContent := match[1]

			// Clean the tweet content (remove HTML tags, decode entities)
			cleanContent := cleanTweetText(rawContent)

			// Skip empty content
			if strings.TrimSpace(cleanContent) == "" {
				log.Printf("   ❌ TweetText %d: Empty content, skipping", i+1)
				continue
			}

			log.Printf("   ✅ TweetText %d: Found content (%.100s...)", i+1, cleanContent)

			// Create a MediaInfo for this thread part (text-only)
			mediaInfo := services.MediaInfo{
				Type:    "text", // Special type for thread text content
				URL:     originalURL,
				Caption: cleanContent,
				// No filename for text-only content
			}

			threadItems = append(threadItems, mediaInfo)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Extracted %d thread content items for @%s", len(threadItems), authorUsername)

	// If we found thread indicators but only 1 content item, the thread might be in replies
	// that aren't loaded in the current view. For now, we'll treat it as a single tweet.
	if hasThreadIndicator && len(threadItems) == 1 {
		log.Printf("🧵 [AUTO-THREAD] Thread indicator found but only 1 content item - thread parts may be in separate replies")

		// Check if the content has natural break points that could be split
		content := threadItems[0].Caption
		if len(content) > 500 && (strings.Contains(content, "👇") || strings.Count(content, "\n\n") >= 3) {
			log.Printf("🧵 [AUTO-THREAD] Long content with potential split points detected")
			// For now, return as single item - could implement intelligent splitting later
		}
	}

	return threadItems
}

// cleanTweetText removes HTML tags and decodes entities from tweet content
func cleanTweetText(rawText string) string {
	text := rawText

	// Remove HTML tags
	text = regexp.MustCompile(`<[^>]*>`).ReplaceAllString(text, "")

	// Decode HTML entities
	text = strings.ReplaceAll(text, "&amp;", "&")
	text = strings.ReplaceAll(text, "&lt;", "<")
	text = strings.ReplaceAll(text, "&gt;", ">")
	text = strings.ReplaceAll(text, "&quot;", `"`)
	text = strings.ReplaceAll(text, "&#39;", "'")
	text = strings.ReplaceAll(text, "&#34;", `"`)

	// Decode JSON escape sequences
	text = strings.ReplaceAll(text, `\"`, `"`)
	text = strings.ReplaceAll(text, `\\n`, "\n")
	text = strings.ReplaceAll(text, `\\t`, "\t")
	text = strings.ReplaceAll(text, `\\r`, "\r")

	// Remove pic.twitter.com links
	picTwitterPattern := regexp.MustCompile(`\s*pic\.twitter\.com/[a-zA-Z0-9]+\s*`)
	text = picTwitterPattern.ReplaceAllString(text, "")

	// Clean up multiple spaces and newlines
	text = regexp.MustCompile(`\s+`).ReplaceAllString(text, " ")
	text = strings.TrimSpace(text)

	return text
}

// parseTwitterThreadURLs extracts follow-up tweet URLs from Twitter HTML, excluding the original tweet
func parseTwitterThreadURLs(html, authorUsername, originalTweetID string) []string {
	var urls []string

	// Debug: Save HTML sample for pattern analysis
	debugSample := html
	if len(debugSample) > 2000 {
		debugSample = debugSample[:2000] + "...[TRUNCATED]"
	}
	log.Printf("🔍 [AUTO-THREAD] HTML sample (first 2000 chars): %s", debugSample)

	// Multiple patterns to find tweet links from the same author in conversation

	// Pattern 1: Basic relative links like /med_goblin/status/1934423928782377439
	linkPattern := regexp.MustCompile(fmt.Sprintf(`/(%s)/status/(\d+)`, regexp.QuoteMeta(authorUsername)))

	// Pattern 2: Full URLs like https://x.com/med_goblin/status/1934423928782377439
	fullURLPattern := regexp.MustCompile(fmt.Sprintf(`https?://(twitter|x)\.com/(%s)/status/(\d+)`, regexp.QuoteMeta(authorUsername)))

	// Pattern 3: Href attributes with quotes
	hrefPattern := regexp.MustCompile(fmt.Sprintf(`href="[^"]*?/(%s)/status/(\d+)[^"]*"`, regexp.QuoteMeta(authorUsername)))

	// Pattern 4: Data attributes that might contain URLs
	dataPattern := regexp.MustCompile(fmt.Sprintf(`data-[^=]*="[^"]*?/(%s)/status/(\d+)[^"]*"`, regexp.QuoteMeta(authorUsername)))

	// Pattern 5: JSON-style URLs (in case of embedded data)
	jsonPattern := regexp.MustCompile(fmt.Sprintf(`"[^"]*?/(%s)/status/(\d+)[^"]*"`, regexp.QuoteMeta(authorUsername)))

	// Pattern 6: URL with query parameters
	queryPattern := regexp.MustCompile(fmt.Sprintf(`https?://(twitter|x)\.com/(%s)/status/(\d+)(?:\?[^"\s>]*)?`, regexp.QuoteMeta(authorUsername)))

	log.Printf("🔍 [AUTO-THREAD] Using %d regex patterns to find thread URLs", 6)

	// Find all matches
	linkMatches := linkPattern.FindAllStringSubmatch(html, -1)
	fullURLMatches := fullURLPattern.FindAllStringSubmatch(html, -1)
	hrefMatches := hrefPattern.FindAllStringSubmatch(html, -1)
	dataMatches := dataPattern.FindAllStringSubmatch(html, -1)
	jsonMatches := jsonPattern.FindAllStringSubmatch(html, -1)
	queryMatches := queryPattern.FindAllStringSubmatch(html, -1)

	log.Printf("🔍 [AUTO-THREAD] Pattern matches - Link: %d, Full URL: %d, Href: %d, Data: %d, JSON: %d, Query: %d",
		len(linkMatches), len(fullURLMatches), len(hrefMatches), len(dataMatches), len(jsonMatches), len(queryMatches))

	// Debug: Log raw matches found
	log.Printf("🔍 [AUTO-THREAD] Raw link matches:")
	for i, match := range linkMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   Link match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Raw full URL matches:")
	for i, match := range fullURLMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   Full URL match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Raw href matches:")
	for i, match := range hrefMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   Href match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Raw data matches:")
	for i, match := range dataMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   Data match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Raw JSON matches:")
	for i, match := range jsonMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   JSON match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Raw query matches:")
	for i, match := range queryMatches {
		if i < 5 { // Log first 5 matches
			log.Printf("   Query match %d: %v", i+1, match)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Original tweet ID to exclude: %s", originalTweetID)

	// Convert relative links to full URLs
	seenTweetIDs := make(map[string]bool)

	for _, match := range linkMatches {
		if len(match) >= 3 {
			username := match[1]
			tweetID := match[2]

			log.Printf("🔍 [AUTO-THREAD] Processing link match: username=%s, tweetID=%s", username, tweetID)

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := fmt.Sprintf("https://x.com/%s/status/%s", username, tweetID)
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	// Add full URLs found in HTML
	for _, match := range fullURLMatches {
		if len(match) >= 4 {
			tweetID := match[3]

			log.Printf("🔍 [AUTO-THREAD] Processing full URL match: tweetID=%s, fullURL=%s", tweetID, match[0])

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := match[0]
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	// Add href URLs found in HTML
	for _, match := range hrefMatches {
		if len(match) >= 3 {
			username := match[1]
			tweetID := match[2]

			log.Printf("🔍 [AUTO-THREAD] Processing href match: username=%s, tweetID=%s", username, tweetID)

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := fmt.Sprintf("https://x.com/%s/status/%s", username, tweetID)
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	// Add data attribute URLs
	for _, match := range dataMatches {
		if len(match) >= 3 {
			username := match[1]
			tweetID := match[2]

			log.Printf("🔍 [AUTO-THREAD] Processing data match: username=%s, tweetID=%s", username, tweetID)

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := fmt.Sprintf("https://x.com/%s/status/%s", username, tweetID)
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	// Add JSON-style URLs
	for _, match := range jsonMatches {
		if len(match) >= 3 {
			username := match[1]
			tweetID := match[2]

			log.Printf("🔍 [AUTO-THREAD] Processing JSON match: username=%s, tweetID=%s", username, tweetID)

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := fmt.Sprintf("https://x.com/%s/status/%s", username, tweetID)
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	// Add query parameter URLs
	for _, match := range queryMatches {
		if len(match) >= 4 {
			tweetID := match[3]

			log.Printf("🔍 [AUTO-THREAD] Processing query match: tweetID=%s, fullURL=%s", tweetID, match[0])

			// Skip the original tweet and duplicates
			if tweetID == originalTweetID {
				log.Printf("   ❌ Skipped: matches original tweet ID (%s)", originalTweetID)
				continue
			}
			if seenTweetIDs[tweetID] {
				log.Printf("   ❌ Skipped: duplicate tweet ID (%s)", tweetID)
				continue
			}
			seenTweetIDs[tweetID] = true

			fullURL := match[0]
			urls = append(urls, fullURL)
			log.Printf("   ✅ Added URL: %s", fullURL)
		}
	}

	log.Printf("🔍 [AUTO-THREAD] Found %d potential follow-up URLs for @%s", len(urls), authorUsername)

	// Debug: Log first few URLs found for troubleshooting
	for i, url := range urls {
		if i < 3 { // Log first 3 URLs
			log.Printf("🔍 [AUTO-THREAD] Found URL %d: %s", i+1, url)
		}
	}

	return urls
}

// handleBotCommand handles all bot commands
func handleBotCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	commandText := strings.Fields(origMessage.Text)[0]

	// Check if command is directed at a specific bot (e.g., /start@other_bot)
	if atIndex := strings.Index(commandText, "@"); atIndex != -1 {
		mentionedBot := strings.ToLower(commandText[atIndex+1:])
		// If a specific bot is mentioned and it's not us, ignore the command
		if (botUsername != "") && (mentionedBot != botUsername) {
			log.Printf("🚫 Ignoring command directed at @%s (we are @%s)", mentionedBot, botUsername)
			return
		}
		// Remove bot mention to get the base command
		commandText = commandText[:atIndex]
	}

	command := strings.ToLower(commandText)
	isAdminCommand := (isGroupAdminCommand(command) == true) && (isAnonymousGroupAdmin(origMessage, origChat) == false)
	isRefused := (isAdminCommand == true) && (canManageGroup(origChat, origUser.Id) == false)

	if isRefused == true {
		log.Printf("🚫 User %d may not use %s in chat %d", origUser.Id, command, origChat.Id)
		replyGroupAdminOnly(origMessage, origChat)
		command = refusedCommand
	}

	log.Printf("🤖 Processing command: %s from user %d in chat %d", command, origUser.Id, origChat.Id)

	switch command {
	case "/start", "/help", "/menu":
		handleStartOrDeepLink(origMessage, origChat, origUser)
	case refusedCommand:
		// Refused above: the user was told only admins may use it.
	case infoCommand:
		handleInfoCommand(origMessage, origChat, origUser)
	case boostCommand:
		handleBoostCommand(origMessage, origChat, origUser)
	case "/stats":
		handleStatsCommand(origMessage, origChat, origUser)
	case "/mylimit":
		handleMyLimitCommand(origMessage, origChat, origUser)
	case "/setlimit":
		handleSetLimitCommand(origMessage, origChat, origUser)
	case "/setgrouplimit":
		handleSetGroupLimitCommand(origMessage, origChat, origUser)
	case "/setgrouptimezone":
		handleSetGroupTimezoneCommand(origMessage, origChat, origUser)
	case "/owner":
		handleOwnerCommand(origMessage, origChat, origUser)
	case "/admin":
		handleAdminCommand(origMessage, origChat, origUser)
	case "/blog":
		handleOwnerCommand(origMessage, origChat, origUser)
	case "/adminstats":
		handleAdminStatsCommand(origMessage, origChat, origUser)
	case "/gated":
		handleGatedCommand(origMessage, origChat, origUser)
	case "/broadcast":
		handleBroadcastCommand(origMessage, origChat, origUser)
	case donateCommand, supportCommand:
		handleDonateCommand(origMessage, origChat, origUser)
	case reportCommand:
		handleReportCommand(origMessage, origChat, origUser)
	case "/reply":
		handleReplyCommand(origMessage, origChat, origUser)
	case paySupportCommand:
		handlePaySupportCommand(origMessage, origChat, origUser)
	case termsCommand:
		handleTermsCommand(origMessage, origChat, origUser)
	case starsRefundCommand:
		handleStarsRefundCommand(origMessage, origChat, origUser)
	default:
		// Unknown command - ignore it
		log.Printf("🚫 Ignoring unknown command: %s from user %d", command, origUser.Id)
	}
}

// handleStartCommand handles /start and /help commands with interactive menu
func handleStartCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	var menuText strings.Builder
	isGroupChat := origChat.Type != "private"

	isStarsEnabled := config.IsStarsSupportEnabled()
	guideText := startGuideText(isStarsEnabled)
	menuText.WriteString(startIntroText)
	platformsText := startPlatformsText()
	menuText.WriteString(platformsText)
	menuText.WriteString(guideText)

	// Commands
	menuText.WriteString("⚡ <b>Commands:</b>\n")
	menuText.WriteString("• /start, /help — Show this menu\n")
	menuText.WriteString("• /info — How I work: chats, groups and limits\n")
	menuText.WriteString("• /stats [period] — View media statistics\n")
	menuText.WriteString("  <i>Periods: today, week, month, year</i>\n")
	menuText.WriteString("• /mylimit — Check your daily media limit\n")
	menuText.WriteString("• /report — Report a bug or issue\n")

	donateLine := startDonateCryptoLine

	if isStarsEnabled == true {
		donateLine = startDonateStarsLine
	}

	menuText.WriteString(donateLine)

	// Admin commands (only in groups)
	if isGroupChat {
		menuText.WriteString("\n👮 <b>Admin Commands:</b>\n")
		menuText.WriteString("• /setlimit @user [limit] — Set user's daily limit\n")
		menuText.WriteString("  <i>Reply to message or use user ID. Set to 0 to remove limit.</i>\n")
		menuText.WriteString("• /setgrouplimit [limit] — Set group default limit\n")
		menuText.WriteString("• /setgrouptimezone [timezone] — Set group timezone\n")
		menuText.WriteString("  <i>Example: America/New_York, Europe/London</i>\n")
	}

	// Footer
	menuText.WriteString("\n━━━━━━━━━━━━━━━━━━━━\n")
	menuText.WriteString("💡 <i>Tip: Just paste a link to get started!</i>")

	// Create interactive keyboard with menu buttons
	keyboard := createMainMenuKeyboard(origChat, origUser.Id)

	helpMsg := payload.TgPlSendMessage{
		ChatId:      origChat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        menuText.String(),
		ReplyMarkup: keyboard,
	}

	message.NewSendMessage(helpMsg)
	log.Printf("✅ Sent interactive help/start message to user %d", origUser.Id)
}

// handleStatsCommand handles /stats command with actual database functionality
func handleStatsCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	// Parse period from command arguments
	args := strings.Fields(origMessage.Text)
	period := "today" // Default period
	if len(args) > 1 {
		period = strings.ToLower(args[1])
	}

	// Validate period
	validPeriods := []string{"today", "week", "month", "year"}
	isValidPeriod := false
	for _, validPeriod := range validPeriods {
		if period == validPeriod {
			isValidPeriod = true
			break
		}
	}

	if !isValidPeriod {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid period. Valid options: <code>today</code>, <code>week</code>, <code>month</code>, <code>year</code>",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get media statistics
	stats, err := services.GetMediaStats(origChat.Id, period)
	if err != nil {
		log.Printf("Error getting media stats: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Error retrieving statistics. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get user statistics
	userStats, err := services.GetUserMediaStats(origChat.Id, period)
	if err != nil {
		log.Printf("Error getting user media stats: %v", err)
	}

	// Build stats message
	var statsText strings.Builder

	// Period header
	periodEmoji := map[string]string{
		"today": "📅",
		"week":  "📊",
		"month": "📉",
		"year":  "📋",
	}

	statsText.WriteString(fmt.Sprintf("%s <b>%s Statistics</b>\n", periodEmoji[period], strings.Title(period)))
	statsText.WriteString(fmt.Sprintf("<i>Chat: %s</i>\n\n", html.EscapeString(origChat.Title)))

	// Overall stats
	if stats.Total == 0 {
		statsText.WriteString("📭 No media shared " + period + ".\n")
	} else {
		statsText.WriteString(fmt.Sprintf("📊 <b>Total Media:</b> %d\n", stats.Total))
		statsText.WriteString(fmt.Sprintf("📷 Photos: %d\n", stats.TotalPhotos))
		statsText.WriteString(fmt.Sprintf("🎥 Videos: %d\n\n", stats.TotalVideos))

		// Platform breakdown
		if len(stats.Platforms) > 0 {
			statsText.WriteString("🌐 <b>By Platform:</b>\n")
			for _, platform := range stats.Platforms {
				emoji := platformEmoji[strings.ToLower(platform.Platform)]
				if emoji == "" {
					emoji = "🔗"
				}

				statsText.WriteString(fmt.Sprintf("%s <b>%s:</b> %d", emoji, strings.Title(platform.Platform), platform.Total))
				if platform.Photos > 0 && platform.Videos > 0 {
					statsText.WriteString(fmt.Sprintf(" (📷%d, 🎥%d)", platform.Photos, platform.Videos))
				}
				statsText.WriteString("\n")
			}
		}

		// User breakdown (only in group chats)
		if origChat.Type != "private" && len(userStats) > 0 {
			statsText.WriteString("\n👥 <b>By User:</b>\n")
			displayCount := 10 // Show top 10 users
			if len(userStats) < displayCount {
				displayCount = len(userStats)
			}

			for i := 0; i < displayCount; i++ {
				user := userStats[i]
				username := user.Username
				if username == "" {
					username = fmt.Sprintf("User %d", user.UserID)
				}

				statsText.WriteString(fmt.Sprintf("• <b>%s:</b> %d", html.EscapeString(username), user.Total))
				if user.Photos > 0 && user.Videos > 0 {
					statsText.WriteString(fmt.Sprintf(" (📷%d, 🎥%d)", user.Photos, user.Videos))
				}
				statsText.WriteString("\n")
			}

			if len(userStats) > displayCount {
				statsText.WriteString(fmt.Sprintf("... and %d more users\n", len(userStats)-displayCount))
			}
		}
	}

	// Create stats message
	statsMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                statsText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(statsMsg)
	log.Printf("📊 Stats command (%s) completed for user %d in chat %d", period, origUser.Id, origChat.Id)
}

// handleMyLimitCommand handles /mylimit command with actual database functionality
func handleMyLimitCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	// Get user's effective limit
	limit, isGroupDefault, err := services.GetEffectiveUserLimit(int64(origUser.Id), origChat.Id)
	if err != nil {
		log.Printf("Error getting user limit: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Error retrieving your limit. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get current daily usage
	dailyCount, err := services.GetDailyMediaCount(int64(origUser.Id), origChat.Id)
	if err != nil {
		log.Printf("Error getting daily media count: %v", err)
		dailyCount = 0
	}

	// Build limit message
	var limitText strings.Builder

	// Header
	limitText.WriteString("🚫 <b>Your Media Limit</b>\n")
	if origChat.Type != "private" {
		limitText.WriteString(fmt.Sprintf("<i>Chat: %s</i>\n\n", html.EscapeString(origChat.Title)))
	} else {
		limitText.WriteString("\n")
	}

	// Current usage
	limitText.WriteString(fmt.Sprintf("📊 <b>Today's Usage:</b> %d media items\n", dailyCount))

	// Limit information
	if limit == 0 {
		limitText.WriteString("🔓 <b>Daily Limit:</b> No limit set\n")
		limitText.WriteString("💚 Status: <b>Unlimited</b>\n")
	} else {
		limitText.WriteString(fmt.Sprintf("🔒 <b>Daily Limit:</b> %d media items\n", limit))

		// Status
		if dailyCount >= limit {
			limitText.WriteString("🔴 Status: <b>Limit Reached</b>\n")
		} else {
			remaining := limit - dailyCount
			limitText.WriteString(fmt.Sprintf("🟢 Status: <b>%d remaining</b>\n", remaining))
		}

		// Limit type
		if isGroupDefault {
			limitText.WriteString("ℹ️ <i>Using group default limit</i>\n")
		} else {
			limitText.WriteString("👤 <i>Individual limit set</i>\n")
		}
	}

	// Reset time information
	if limit > 0 {
		resetTime, timeUntilReset, err := services.GetTimezoneAwareResetTime(origChat.Id)
		if err == nil {
			limitText.WriteString(fmt.Sprintf("\n🕐 <b>Limit resets:</b> %s\n", formatDuration(timeUntilReset)))
			limitText.WriteString(fmt.Sprintf("📅 <b>Reset time:</b> %s\n", resetTime.Format("15:04 MST")))
		}
	}

	// Footer
	if origChat.Type != "private" {
		limitText.WriteString("\n💡 <i>Admins can modify limits with /setlimit</i>")
	}

	limitMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                limitText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(limitMsg)
	log.Printf("🚫 MyLimit command completed for user %d in chat %d (limit: %d, used: %d)", origUser.Id, origChat.Id, limit, dailyCount)
}

// formatDuration formats a duration into a human-readable string
func formatDuration(d time.Duration) string {
	if d < time.Hour {
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	} else if d < 24*time.Hour {
		hours := int(d.Hours())
		minutes := int(d.Minutes()) % 60
		if minutes == 0 {
			return fmt.Sprintf("%d hours", hours)
		}
		return fmt.Sprintf("%d hours %d minutes", hours, minutes)
	} else {
		days := int(d.Hours()) / 24
		hours := int(d.Hours()) % 24
		if hours == 0 {
			return fmt.Sprintf("%d days", days)
		}
		return fmt.Sprintf("%d days %d hours", days, hours)
	}
}

// handleSetLimitCommand handles /setlimit command with actual database functionality
func handleSetLimitCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if origChat.Type == "private" {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                "❌ This command only works in groups, not private chats.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	args := strings.Fields(origMessage.Text)

	// Parse arguments
	var targetUserID int64
	var limitValue int
	var err error

	if len(args) == 2 {
		// Format: /setlimit <limit> (for replied message)
		limitValue, err = strconv.Atoi(args[1])
		if err != nil {
			errorMsg := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				ParseMode:           payload.ParseModeHTML,
				Text:                "❌ Invalid limit value. Please use a number.\n\n<b>Usage:</b>\n• Reply to user's message + <code>/setlimit 5</code>\n• <code>/setlimit 123456789 10</code>",
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
			}
			message.NewSendMessage(errorMsg)
			return
		}

		// Check if this is a reply to another message
		if origMessage.ReplyToMessage != nil && origMessage.ReplyToMessage.From.Id != 0 {
			targetUserID = int64(origMessage.ReplyToMessage.From.Id)
		} else {
			errorMsg := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				ParseMode:           payload.ParseModeHTML,
				Text:                "❌ Please reply to a user's message or provide user ID.\n\n<b>Usage:</b>\n• Reply to user's message + <code>/setlimit 5</code>\n• <code>/setlimit 123456789 10</code>",
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
			}
			message.NewSendMessage(errorMsg)
			return
		}
	} else if len(args) == 3 {
		// Format: /setlimit <user_id> <limit>
		targetUserID, err = strconv.ParseInt(args[1], 10, 64)
		if err != nil {
			errorMsg := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				ParseMode:           payload.ParseModeHTML,
				Text:                "❌ Invalid user ID. Please use a valid number.\n\n<b>Usage:</b>\n• Reply to user's message + <code>/setlimit 5</code>\n• <code>/setlimit 123456789 10</code>",
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
			}
			message.NewSendMessage(errorMsg)
			return
		}

		limitValue, err = strconv.Atoi(args[2])
		if err != nil {
			errorMsg := payload.TgPlSendMessage{
				ChatId:              origChat.Id,
				ParseMode:           payload.ParseModeHTML,
				Text:                "❌ Invalid limit value. Please use a number.\n\n<b>Usage:</b>\n• Reply to user's message + <code>/setlimit 5</code>\n• <code>/setlimit 123456789 10</code>",
				ReplyToMessageId:    origMessage.MessageId,
				DisableNotification: true,
			}
			message.NewSendMessage(errorMsg)
			return
		}
	} else {
		// Invalid format
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid command format.\n\n<b>Usage:</b>\n• Reply to user's message + <code>/setlimit 5</code>\n• <code>/setlimit 123456789 10</code>\n• <code>/setlimit 0</code> (remove limit)",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Validate limit value
	if limitValue < 0 {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Limit value cannot be negative. Use 0 to remove limit.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Set the limit
	err = services.SetUserMediaLimit(targetUserID, origChat.Id, limitValue)
	if err != nil {
		log.Printf("Error setting user limit: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Error setting user limit. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get current usage for the user
	dailyCount, err := services.GetDailyMediaCount(targetUserID, origChat.Id)
	if err != nil {
		log.Printf("Error getting daily media count: %v", err)
		dailyCount = 0
	}

	// Build success message
	var successText strings.Builder
	successText.WriteString("✅ <b>User Limit Updated</b>\n\n")

	if limitValue == 0 {
		successText.WriteString(fmt.Sprintf("🔓 <b>User %d:</b> Individual limit removed\n", targetUserID))
		removedStatus := removedUserLimitStatus(targetUserID, origChat.Id)
		successText.WriteString(removedStatus)
	} else {
		successText.WriteString(fmt.Sprintf("🔒 <b>User %d:</b> Limit set to %d\n", targetUserID, limitValue))
		successText.WriteString(fmt.Sprintf("📊 <b>Today's Usage:</b> %d media items\n", dailyCount))

		if dailyCount >= limitValue {
			successText.WriteString("🔴 Status: <b>Limit Reached</b>\n")
		} else {
			remaining := limitValue - dailyCount
			successText.WriteString(fmt.Sprintf("🟢 Status: <b>%d remaining</b>\n", remaining))
		}
	}

	successText.WriteString(fmt.Sprintf("\n👮 <i>Set by admin: %s</i>", html.EscapeString(origUser.Username)))
	isInForce := isLimitInForce(origChat.Id, targetUserID)
	deleteRightNote := limitDeleteRightNoteFor(origChat.Id, isInForce)
	successText.WriteString(deleteRightNote)

	successMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                successText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(successMsg)
	log.Printf("👮 SetLimit command completed by user %d in chat %d (target: %d, limit: %d)", origUser.Id, origChat.Id, targetUserID, limitValue)
}

// handleSetGroupLimitCommand handles /setgrouplimit command with actual database functionality
func handleSetGroupLimitCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if origChat.Type == "private" {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                "❌ Group limit commands only work in groups, not private chats.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	args := strings.Fields(origMessage.Text)

	// Check if limit value is provided
	if len(args) != 2 {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid command format.\n\n<b>Usage:</b>\n• <code>/setgrouplimit 5</code> (set limit to 5)\n• <code>/setgrouplimit 0</code> (remove limit)",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Parse limit value
	limitValue, err := strconv.Atoi(args[1])
	if err != nil {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid limit value. Please use a number.\n\n<b>Usage:</b>\n• <code>/setgrouplimit 5</code> (set limit to 5)\n• <code>/setgrouplimit 0</code> (remove limit)",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Validate limit value
	if limitValue < 0 {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Limit value cannot be negative. Use 0 to remove limit.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Set the group limit
	err = services.SetGroupMediaLimit(origChat.Id, origChat.Title, limitValue)
	if err != nil {
		log.Printf("Error setting group limit: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Error setting group limit. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Build success message
	var successText strings.Builder
	successText.WriteString("✅ <b>Group Default Limit Updated</b>\n\n")

	if limitValue == 0 {
		successText.WriteString("🔓 <b>Group Limit:</b> Removed\n")
		removedStatus := removedGroupLimitStatus(origChat.Id)
		successText.WriteString(removedStatus)
	} else {
		successText.WriteString(fmt.Sprintf("🔒 <b>Group Limit:</b> %d media items per day\n", limitValue))
		successText.WriteString("📋 <b>Status:</b> Applied to all users without individual limits\n")
	}

	// Get current timezone
	timezone, err := services.GetGroupTimezone(origChat.Id)
	if err == nil && timezone != "" {
		successText.WriteString(fmt.Sprintf("🌍 <b>Timezone:</b> %s\n", timezone))
	}

	successText.WriteString(fmt.Sprintf("\n👮 <i>Set by admin: %s</i>", html.EscapeString(origUser.Username)))
	successText.WriteString("\n\n💡 <i>Individual user limits override group default</i>")
	isInForce := isLimitInForce(origChat.Id, anyUserID)
	deleteRightNote := limitDeleteRightNoteFor(origChat.Id, isInForce)
	successText.WriteString(deleteRightNote)

	successMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                successText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(successMsg)
	log.Printf("🏢 SetGroupLimit command completed by user %d in chat %d (limit: %d)", origUser.Id, origChat.Id, limitValue)
}

// handleSetGroupTimezoneCommand handles /setgrouptimezone command with actual database functionality
func handleSetGroupTimezoneCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if origChat.Type == "private" {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                "❌ Group timezone commands only work in groups, not private chats.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	args := strings.Fields(origMessage.Text)

	// Check if timezone is provided
	if len(args) != 2 {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid command format.\n\n<b>Usage:</b>\n• <code>/setgrouptimezone America/New_York</code>\n• <code>/setgrouptimezone Europe/London</code>\n• <code>/setgrouptimezone UTC</code>\n\n<b>Common timezones:</b>\n• UTC, GMT\n• America/New_York, America/Los_Angeles\n• Europe/London, Europe/Paris, Europe/Berlin\n• Asia/Tokyo, Asia/Shanghai, Asia/Dubai\n• Australia/Sydney, Australia/Melbourne",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Parse timezone
	timezone := args[1]

	// Validate timezone
	if !isTimezoneValid(timezone) {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                fmt.Sprintf("❌ Invalid timezone: <code>%s</code>\n\n<b>Usage:</b>\n• <code>/setgrouptimezone America/New_York</code>\n• <code>/setgrouptimezone Europe/London</code>\n• <code>/setgrouptimezone UTC</code>\n\n<b>Common timezones:</b>\n• UTC, GMT\n• America/New_York, America/Los_Angeles\n• Europe/London, Europe/Paris, Europe/Berlin\n• Asia/Tokyo, Asia/Shanghai, Asia/Dubai\n• Australia/Sydney, Australia/Melbourne", html.EscapeString(timezone)),
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Set the group timezone
	err := services.SetGroupTimezone(origChat.Id, origChat.Title, timezone)
	if err != nil {
		log.Printf("Error setting group timezone: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Error setting group timezone. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get current time in the new timezone
	loc := loadTimezoneWithFallback(timezone)
	currentTime := time.Now().In(loc)

	// Calculate next reset time
	_, timeUntilReset, err := services.GetTimezoneAwareResetTime(origChat.Id)
	if err != nil {
		log.Printf("Error getting reset time: %v", err)
	}

	// Build success message
	var successText strings.Builder
	successText.WriteString("✅ <b>Group Timezone Updated</b>\n\n")
	successText.WriteString(fmt.Sprintf("🌍 <b>Timezone:</b> %s\n", timezone))
	successText.WriteString(fmt.Sprintf("🕐 <b>Current time:</b> %s\n", currentTime.Format("15:04:05 MST")))

	if timeUntilReset > 0 {
		successText.WriteString(fmt.Sprintf("⏰ <b>Next limit reset:</b> %s\n", formatDuration(timeUntilReset)))
	}

	// Get current group limit
	groupLimit, err := services.GetGroupMediaLimit(origChat.Id)
	if err == nil && groupLimit > 0 {
		successText.WriteString(fmt.Sprintf("🔒 <b>Group Limit:</b> %d media items per day\n", groupLimit))
	}

	successText.WriteString(fmt.Sprintf("\n👮 <i>Set by admin: %s</i>", html.EscapeString(origUser.Username)))
	successText.WriteString("\n\n💡 <i>Daily limits now reset at midnight in this timezone</i>")

	successMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                successText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(successMsg)
	log.Printf("🌍 SetGroupTimezone command completed by user %d in chat %d (timezone: %s)", origUser.Id, origChat.Id, timezone)
}

// getBroadcastAnnouncement returns the predefined announcement message
func getBroadcastAnnouncement() string {
	isStarsEnabled := config.IsStarsSupportEnabled()
	result := buildBroadcastAnnouncement(isStarsEnabled)

	return result
}

// handleBroadcastCommand handles /broadcast command (owner only)
// Usage: /broadcast (sends predefined announcement) or /broadcast custom text
func handleBroadcastCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	// Check if user is the bot owner
	adminUserID := config.GetAdminUserID()
	if adminUserID == 0 {
		log.Printf("⚠️ Broadcast requested but ADMIN_USER_ID not configured")
		return
	}

	if int64(origUser.Id) != adminUserID {
		log.Printf("🚫 Unauthorized broadcast request from user %d", origUser.Id)
		return
	}

	// Parse optional custom text after "/broadcast "
	broadcastText := ""
	if idx := strings.Index(origMessage.Text, " "); idx >= 0 {
		broadcastText = strings.TrimSpace(origMessage.Text[idx+1:])
	}

	// If no custom text, use the predefined announcement
	if broadcastText == "" {
		broadcastText = getBroadcastAnnouncement()
	}

	// Get all individual user IDs (no groups)
	userIDs, err := services.GetAllDistinctUserIDs()
	if err != nil {
		log.Printf("❌ Failed to get user IDs for broadcast: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("❌ Failed to get user list: %v", err),
		}
		message.NewSendMessage(errorMsg)
		return
	}

	if len(userIDs) == 0 {
		errorMsg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      "⚠️ No users found in the database.",
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// TESTING MODE: only send to owner
	testMode := true
	if testMode {
		log.Printf("📢 Broadcast (TEST MODE): sending only to owner %d", adminUserID)
		msgPayload := payload.TgPlSendMessage{
			ChatId:                adminUserID,
			ParseMode:             payload.ParseModeHTML,
			Text:                  broadcastText,
			DisableWebPagePreview: true,
		}
		message.NewSendMessage(msgPayload)

		confirmMsg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("✅ <b>TEST broadcast sent to you only.</b>\n\nTotal individual users in DB: %d\n\nTo enable real broadcast, update <code>testMode</code> in the code.", len(userIDs)),
		}
		message.NewSendMessage(confirmMsg)
		return
	}

	// PRODUCTION MODE: send to all individual users
	log.Printf("📢 Broadcasting to %d users", len(userIDs))
	sent := 0
	failed := 0

	for _, userID := range userIDs {
		msgPayload := payload.TgPlSendMessage{
			ChatId:                userID,
			ParseMode:             payload.ParseModeHTML,
			Text:                  broadcastText,
			DisableNotification:   true,
			DisableWebPagePreview: true,
		}
		message.NewSendMessage(msgPayload)
		sent++

		// Telegram rate limit: ~30 msg/sec, use 50ms delay to be safe
		time.Sleep(50 * time.Millisecond)
	}

	log.Printf("📢 Broadcast complete: %d sent, %d failed", sent, failed)

	confirmMsg := payload.TgPlSendMessage{
		ChatId:    origChat.Id,
		ParseMode: payload.ParseModeHTML,
		Text:      fmt.Sprintf("✅ <b>Broadcast complete!</b>\n\nSent: %d\nFailed: %d\nTotal users: %d", sent, failed, len(userIDs)),
	}
	message.NewSendMessage(confirmMsg)
}

// handleAdminStatsCommand handles /adminstats command (admin only)
func handleAdminStatsCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	// Check if user is admin
	adminUserID := config.GetAdminUserID()
	if adminUserID == 0 {
		log.Printf("⚠️ Admin stats requested but ADMIN_USER_ID not configured")
		return
	}

	if int64(origUser.Id) != adminUserID {
		log.Printf("🚫 Unauthorized admin stats request from user %d (admin is %d)", origUser.Id, adminUserID)
		return
	}

	// Parse arguments
	args := strings.Fields(origMessage.Text)

	// Check for subcommand: /adminstats chats [period]
	if (len(args) > 1) && (strings.ToLower(args[1]) == "chats") {
		period := "all"
		if len(args) > 2 {
			period = strings.ToLower(args[2])
		}
		handleAdminChatsCommand(origMessage, origChat, period)
		return
	}

	// Parse period from command arguments (default: all)
	period := "all"
	if len(args) > 1 {
		period = strings.ToLower(args[1])
	}

	// Validate period
	validPeriods := map[string]bool{"today": true, "week": true, "month": true, "year": true, "all": true}
	if !validPeriods[period] {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid period. Use: <code>today</code>, <code>week</code>, <code>month</code>, <code>year</code>, or <code>all</code>\n\n💡 Or use <code>/adminstats chats [period]</code> to see all chats",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get global stats
	stats, err := services.GetGlobalStats(period)
	if err != nil {
		log.Printf("Error getting global stats: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                "❌ Error fetching statistics. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Build response message
	var statsText strings.Builder
	periodLabels := map[string]string{
		"today": "Today",
		"week":  "Last 7 Days",
		"month": "Last 30 Days",
		"year":  "Last Year",
		"all":   "All Time",
	}

	statsText.WriteString(fmt.Sprintf("📊 <b>Bot Admin Statistics</b>\n"))
	statsText.WriteString(fmt.Sprintf("📅 <i>Period: %s</i>\n\n", periodLabels[period]))

	// Overview
	statsText.WriteString("<b>📈 Overview</b>\n")
	statsText.WriteString(fmt.Sprintf("• Chats: <b>%d</b>\n", stats.TotalChats))
	statsText.WriteString(fmt.Sprintf("• Total Media: <b>%d</b>\n", stats.TotalLinks))
	statsText.WriteString(fmt.Sprintf("  └ 📷 Photos: %d\n", stats.TotalPhotos))
	statsText.WriteString(fmt.Sprintf("  └ 🎬 Videos: %d\n", stats.TotalVideos))
	if stats.TotalDocuments > 0 {
		statsText.WriteString(fmt.Sprintf("  └ 📄 Documents: %d\n", stats.TotalDocuments))
	}

	// Platform breakdown
	if len(stats.PlatformStats) > 0 {
		statsText.WriteString("\n<b>🌐 By Platform</b>\n")
		for _, ps := range stats.PlatformStats {
			emoji := platformEmoji[strings.ToLower(ps.Platform)]
			if emoji == "" {
				emoji = "📱"
			}
			statsText.WriteString(fmt.Sprintf("• %s %s: <b>%d</b> (📷%d 🎬%d)\n",
				emoji, ps.Platform, ps.Total, ps.Photos, ps.Videos))
		}
	}

	// Top chats
	if len(stats.TopChats) > 0 {
		statsText.WriteString("\n<b>🏆 Top Chats</b>\n")
		for i, cs := range stats.TopChats {
			if i >= 5 {
				break
			}
			chatName := cs.ChatTitle
			if len(chatName) > 25 {
				chatName = chatName[:22] + "..."
			}
			statsText.WriteString(fmt.Sprintf("%d. %s: <b>%d</b>\n", i+1, html.EscapeString(chatName), cs.Total))
		}
	}

	paidStats := paidFetchingStatsText()
	statsText.WriteString(paidStats)

	statsText.WriteString("\n━━━━━━━━━━━━━━━━━━━━")
	statsText.WriteString("\n💡 <code>/adminstats [period]</code> - change period")
	statsText.WriteString("\n💡 <code>/adminstats chats [period]</code> - all chats")

	statsMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                statsText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}

	message.NewSendMessage(statsMsg)
	log.Printf("📊 Admin stats command completed for user %d (period: %s)", origUser.Id, period)
}

// handleAdminChatsCommand handles /adminstats chats subcommand
func handleAdminChatsCommand(origMessage *response.TgMessage, origChat *response.TgChat, period string) {
	// Validate period
	validPeriods := map[string]bool{"today": true, "week": true, "month": true, "year": true, "all": true}
	if !validPeriods[period] {
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			ParseMode:           payload.ParseModeHTML,
			Text:                "❌ Invalid period. Use: <code>today</code>, <code>week</code>, <code>month</code>, <code>year</code>, or <code>all</code>",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	// Get all chats with stats
	chats, err := services.GetAllChatsWithStats(period)
	if err != nil {
		log.Printf("Error getting all chats: %v", err)
		errorMsg := payload.TgPlSendMessage{
			ChatId:              origChat.Id,
			Text:                "❌ Error fetching chat statistics. Please try again later.",
			ReplyToMessageId:    origMessage.MessageId,
			DisableNotification: true,
		}
		message.NewSendMessage(errorMsg)
		return
	}

	periodLabels := map[string]string{
		"today": "Today",
		"week":  "Last 7 Days",
		"month": "Last 30 Days",
		"year":  "Last Year",
		"all":   "All Time",
	}

	// Build response - may need multiple messages if too long
	var statsText strings.Builder
	statsText.WriteString(fmt.Sprintf("📋 <b>All Chats Statistics</b>\n"))
	statsText.WriteString(fmt.Sprintf("📅 <i>Period: %s</i>\n", periodLabels[period]))
	statsText.WriteString(fmt.Sprintf("📊 <i>Total: %d chats</i>\n\n", len(chats)))

	if len(chats) == 0 {
		statsText.WriteString("<i>No chat activity in this period</i>")
	} else {
		for i, cs := range chats {
			chatLine := fmt.Sprintf("<b>%d.</b> %s\n    📷%d 🎬%d 📄%d = <b>%d</b>\n",
				i+1,
				html.EscapeString(cs.ChatTitle),
				cs.Photos,
				cs.Videos,
				cs.Documents,
				cs.Total,
			)

			// Check if adding this line would exceed Telegram's message limit (4096 chars)
			if statsText.Len()+len(chatLine) > 3900 {
				// Send current message and start a new one
				statsMsg := payload.TgPlSendMessage{
					ChatId:              origChat.Id,
					ParseMode:           payload.ParseModeHTML,
					Text:                statsText.String(),
					DisableNotification: true,
				}
				message.NewSendMessage(statsMsg)

				// Reset for continuation
				statsText.Reset()
				statsText.WriteString("<b>📋 All Chats (continued)</b>\n\n")
			}

			statsText.WriteString(chatLine)
		}
	}

	// Send final message
	statsMsg := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                statsText.String(),
		ReplyToMessageId:    origMessage.MessageId,
		DisableNotification: true,
	}
	message.NewSendMessage(statsMsg)
	log.Printf("📋 Admin chats command completed (period: %s, chats: %d)", period, len(chats))
}

// createMainMenuKeyboard creates the interactive main menu keyboard
func createMainMenuKeyboard(chat *response.TgChat, userID int) *api.TgInlineKeyboardMarkup {
	isGroupChat := (chat.Type != chatTypePrivate)

	// First row - Today and Week stats
	buttons := [][]api.TgInlineKeyboardButton{
		{
			{Text: "📅 Today Stats", CallbackData: "/stats today"},
			{Text: "📊 Week Stats", CallbackData: "/stats week"},
		},
	}

	// Second row - Month and Year stats
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "📉 Month Stats", CallbackData: "/stats month"},
		{Text: "📋 Year Stats", CallbackData: "/stats year"},
	})

	// Third row - User actions
	if isGroupChat {
		// Group chat - show user limit check
		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: "🚫 My Limit", CallbackData: "/mylimit"},
		})

		// Group admin actions
		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: "👮 Set User Limit", CallbackData: callbackSetLimitStart},
			{Text: "🏢 Group Settings", CallbackData: callbackGroupSettings},
		})
	} else {
		// Private chat - only show user limit
		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: "🚫 My Limit", CallbackData: "/mylimit"},
		})
	}

	// Owner panel button (only for the bot owner)
	if isOwner(userID) {
		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: "🔧 Owner Panel", CallbackData: "/owner"},
		})
	}

	// Support and bug report row; in a group support links to the private
	// chat, so the donate screen never appears in the group
	supportButton := postSupportButton(chat)
	reportButton := api.TgInlineKeyboardButton{Text: reportMenuButtonText, CallbackData: reportCommand}
	supportRow := []api.TgInlineKeyboardButton{supportButton, reportButton}

	// Without the bot's username a group can't get the private-chat link.
	if (isGroupChat == true) && (botUsername == "") {
		supportRow = []api.TgInlineKeyboardButton{reportButton}
	}

	buttons = append(buttons, supportRow)

	// Group boost, while Stars support is on
	boostButton, hasBoost := groupBoostButton(chat.Id)
	isBoostShown := (isGroupChat == true) && (hasBoost == true) && (config.IsStarsSupportEnabled() == true)

	if isBoostShown == true {
		buttons = append(buttons, []api.TgInlineKeyboardButton{boostButton})
	}

	// Last row - Help (refresh menu)
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "🔄 Refresh Menu", CallbackData: "/help"},
	})

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// handleCallbackQuery checks that Group Settings buttons are pressed by a
// group admin, then dispatches the button.
func handleCallbackQuery(callbackQuery *response.TgCallbackQuery) {
	isAdminButton := isGroupAdminCallback(callbackQuery.Data)
	isAllowed := (isAdminButton == false) || (canManageGroup(&callbackQuery.Message.Chat, callbackQuery.From.Id) == true)

	if isAllowed == true {
		dispatchCallbackQuery(callbackQuery)
	}

	if isAllowed == false {
		log.Printf("🚫 User %d may not use %s in chat %d", callbackQuery.From.Id, callbackQuery.Data, callbackQuery.Message.Chat.Id)
		answerCallbackQueryText(callbackQuery.Id, groupAdminOnlyText)
	}
}

// dispatchCallbackQuery runs the handler of a button press.
func dispatchCallbackQuery(callbackQuery *response.TgCallbackQuery) {
	log.Printf("📱 Handling callback query: %s from user %d", callbackQuery.Data, callbackQuery.From.Id)

	// Create a fake message object to reuse existing command handlers
	fakeMessage := response.TgMessage{
		MessageId: callbackQuery.Message.MessageId,
		From:      callbackQuery.From,
		Chat:      callbackQuery.Message.Chat,
		Text:      callbackQuery.Data,
		Date:      int(time.Now().Unix()),
	}

	// Process the command based on callback data
	switch {
	case strings.HasPrefix(callbackQuery.Data, "/stats"):
		handleStatsCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	case strings.HasPrefix(callbackQuery.Data, "/mylimit"):
		handleMyLimitCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	case callbackQuery.Data == donateCommand:
		handleDonateCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	case callbackQuery.Data == reportCommand:
		sendReportPrompt(&callbackQuery.Message.Chat, &callbackQuery.From, 0)
	case callbackQuery.Data == reportFailedCallback:
		handleReportFailedCallback(callbackQuery)
	case callbackQuery.Data == reportPostCallback:
		handleReportPostCallback(callbackQuery)
	case isReportPromptCallback(callbackQuery.Data) == true:
		handleReportPromptCallback(callbackQuery)
	case isBoostTierCallback(callbackQuery.Data) == true:
		handleBoostTierCallback(callbackQuery)
	case isPostButtonToggleCallback(callbackQuery.Data) == true:
		handlePostButtonToggleCallback(callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, "/help"):
		handleStartCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	case callbackQuery.Data == callbackSetLimitStart:
		handleSetLimitStartCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
	case callbackQuery.Data == callbackGroupSettings:
		handleGroupSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
	case strings.HasPrefix(callbackQuery.Data, callbackSetGroupLimitPrefix):
		handleSetGroupLimitCallback(callbackQuery)
	case callbackQuery.Data == callbackTimezoneMenu:
		handleTimezoneMenuCallback(&callbackQuery.Message.Chat, &callbackQuery.From)
	case strings.HasPrefix(callbackQuery.Data, callbackTimezoneRegionPrefix):
		handleTimezoneRegionCallback(callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, callbackSetTimezonePrefix):
		handleSetTimezoneCallback(callbackQuery)
	case callbackQuery.Data == callbackPlatformSettings:
		handlePlatformSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
	case strings.HasPrefix(callbackQuery.Data, callbackTogglePlatformPrefix):
		handleTogglePlatformCallback(*callbackQuery)
	case callbackQuery.Data == callbackPlatformEnableAll:
		handlePlatformEnableAllCallback(*callbackQuery)
	case callbackQuery.Data == callbackPlatformDisableAll:
		handlePlatformDisableAllCallback(*callbackQuery)
	case callbackQuery.Data == callbackDescriptionSettings:
		handleDescriptionSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
	case strings.HasPrefix(callbackQuery.Data, callbackToggleDescriptionPrefix):
		handleToggleDescriptionCallback(*callbackQuery)
	case callbackQuery.Data == callbackDescriptionEnableAll:
		handleDescriptionEnableAllCallback(*callbackQuery)
	case callbackQuery.Data == callbackDescriptionDisableAll:
		handleDescriptionDisableAllCallback(*callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, "/owner"):
		handleOwnerCallback(callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, "/blog_"):
		handleBlogCallback(callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, "/broadcast_"):
		handleBroadcastCallback(callbackQuery)
	case strings.HasPrefix(callbackQuery.Data, supportCallbackPrefix):
		handleSupportTierCallback(callbackQuery)
	case isSettingsApprovalCallback(callbackQuery.Data) == true:
		handleSettingsApprovalCallback(callbackQuery)
	default:
		log.Printf("🤷 Unknown callback query: %s", callbackQuery.Data)
	}

	// Answer the callback query to remove the loading state, unless its
	// handler answered it with a toast
	if isSelfAnsweredCallback(callbackQuery.Data) == false {
		answerCallbackQuery(callbackQuery.Id)
	}
}

// handleSetLimitStartCallback handles the "Set User Limit" button press
func handleSetLimitStartCallback(origChat *response.TgChat, origUser *response.TgUser, messageId int) {
	log.Printf("👮 Admin %d initiated set limit process in chat %d", origUser.Id, origChat.Id)

	instructionMsg := payload.TgPlSendMessage{
		ChatId:    origChat.Id,
		ParseMode: payload.ParseModeHTML,
		Text:      "👮 <b>Set User Media Limit</b>\n\n📝 <b>How to set limits:</b>\n\n🔹 <b>Reply to user's message + send:</b>\n   <code>/setlimit [number]</code>\n\n🔹 <b>Or use user ID:</b>\n   <code>/setlimit [user_id] [number]</code>\n\n📋 <b>Examples:</b>\n• <code>/setlimit 5</code> (reply to user)\n• <code>/setlimit 123456789 10</code> (user ID)\n• <code>/setlimit 0</code> (remove limit)\n\n💡 <i>Tip: Reply to someone's message, then send the command for easiest setup!</i>",
	}

	message.NewSendMessage(instructionMsg)
}

// handleGroupSettingsCallback handles the "Group Settings" button press
func handleGroupSettingsCallback(origChat *response.TgChat, origUser *response.TgUser, messageId int) {
	log.Printf("🏢 Admin %d opened group settings in chat %d", origUser.Id, origChat.Id)
	text, err := buildGroupSettingsText(origChat)

	if err != nil {
		log.Printf("Error getting group limit info: %v", err)
		text = groupSettingsErrorText
	}

	settingsMsg := payload.TgPlSendMessage{
		ChatId:    origChat.Id,
		ParseMode: payload.ParseModeHTML,
		Text:      text,
	}

	// The settings buttons only come with the settings themselves.
	if err == nil {
		settingsMsg.ReplyMarkup = createGroupSettingsKeyboard()
	}

	message.NewSendMessage(settingsMsg)
}

// groupSettingsErrorText replaces the Group Settings text when it can't be read.
const groupSettingsErrorText = "❌ Error retrieving group settings. Please try again later."

// buildGroupSettingsText renders the Group Settings message from fresh
// reads of the group's limits and buttons; buttons that can't be read show
// as unavailable instead of a guessed state.
func buildGroupSettingsText(origChat *response.TgChat) (string, error) {
	result := ""
	groupInfo, err := services.GetGroupLimitInfo(origChat.Id)
	buttons := services.ChatButtonSettings{}

	buttonsErr := err

	if err == nil {
		buttons, buttonsErr = getGroupButtonSettings(origChat.Id)
	}

	postButtonsLines := groupPostButtonsStatusLines(buttons)

	if buttonsErr != nil {
		postButtonsLines = postButtonsUnavailableLines
	}

	if err == nil {
		result = renderGroupSettingsText(origChat, groupInfo, postButtonsLines)
	}

	return result, err
}

// renderGroupSettingsText renders the Group Settings message from the
// group's limit info.
func renderGroupSettingsText(origChat *response.TgChat, groupInfo *services.GroupLimitInfo, postButtonsLines string) string {
	var settingsText strings.Builder
	settingsText.WriteString("🏢 <b>Group Settings</b>\n")
	settingsText.WriteString(fmt.Sprintf("<i>Chat: %s</i>\n\n", html.EscapeString(origChat.Title)))

	// Group limit settings
	settingsText.WriteString("📊 <b>Group Default Limit:</b>\n")
	if groupInfo.DefaultDailyLimit == 0 {
		settingsText.WriteString("🔓 No default limit set\n")
		settingsText.WriteString("💚 <b>Status:</b> Users have unlimited access\n")
	} else {
		settingsText.WriteString(fmt.Sprintf("🔒 %d media items per day\n", groupInfo.DefaultDailyLimit))
		settingsText.WriteString("📋 <b>Status:</b> Applied to users without individual limits\n")
	}

	settingsText.WriteString(postButtonsLines)

	// Timezone settings
	settingsText.WriteString(fmt.Sprintf("\n🌍 <b>Timezone:</b> %s\n", groupInfo.Timezone))

	// Get current time in group timezone
	loc, err := time.LoadLocation(groupInfo.Timezone)
	if err == nil {
		currentTime := time.Now().In(loc)
		settingsText.WriteString(fmt.Sprintf("🕐 <b>Current time:</b> %s\n", currentTime.Format("15:04:05 MST")))

		// Calculate next reset time
		_, timeUntilReset, err := services.GetTimezoneAwareResetTime(origChat.Id)
		if err == nil && timeUntilReset > 0 {
			settingsText.WriteString(fmt.Sprintf("⏰ <b>Next limit reset:</b> %s\n", formatDuration(timeUntilReset)))
		}
	}

	// Management commands
	settingsText.WriteString("\n⚙️ <b>Management Commands:</b>\n")
	settingsText.WriteString("• <code>/setgrouplimit [number]</code> - Set group default limit\n")
	settingsText.WriteString("• <code>/setgrouptimezone [timezone]</code> - Set group timezone\n")
	settingsText.WriteString("• <code>/setlimit @user [number]</code> - Set individual user limit\n")

	// Examples
	settingsText.WriteString("\n💡 <b>Examples:</b>\n")
	settingsText.WriteString("• <code>/setgrouplimit 5</code> (5 items per day)\n")
	settingsText.WriteString("• <code>/setgrouplimit 0</code> (remove limit)\n")
	settingsText.WriteString("• <code>/setgrouptimezone Europe/London</code>\n")
	settingsText.WriteString("• <code>/setgrouptimezone America/New_York</code>\n")

	// Footer
	settingsText.WriteString("\n━━━━━━━━━━━━━━━━━━━━\n")
	settingsText.WriteString("📈 Use buttons below to configure settings")

	result := settingsText.String()

	return result
}

// createGroupSettingsKeyboard creates the interactive keyboard for group settings
func createGroupSettingsKeyboard() *api.TgInlineKeyboardMarkup {
	buttons := [][]api.TgInlineKeyboardButton{
		// First row - Set limits
		{
			{Text: "🔒 Set Limit: 5/day", CallbackData: "/setgrouplimit_5"},
			{Text: "🔒 Set Limit: 10/day", CallbackData: "/setgrouplimit_10"},
		},
		// Second row - More limit options
		{
			{Text: "🔒 Set Limit: 20/day", CallbackData: "/setgrouplimit_20"},
			{Text: "🔓 Remove Limit", CallbackData: "/setgrouplimit_0"},
		},
		// Third row - Custom limit
		{
			{Text: "⚙️ Set Custom Limit", CallbackData: "/setgrouplimit_custom"},
		},
		// Fourth row - Platform settings
		{
			{Text: "📱 Platform Settings", CallbackData: callbackPlatformSettings},
		},
		// Fifth row - Description settings
		{
			{Text: "📝 Description Settings", CallbackData: callbackDescriptionSettings},
		},
		// Sixth row - Timezone settings
		{
			{Text: "🌍 Change Timezone", CallbackData: callbackTimezoneMenu},
		},
		// Buttons under posts
		{
			{Text: reportButtonToggleText, CallbackData: reportButtonToggleCallback},
			{Text: supportButtonToggleText, CallbackData: supportButtonToggleCallback},
		},
		// Sixth row - Back to main menu
		{
			{Text: "⬅️ Back to Main Menu", CallbackData: "/help"},
		},
	}

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// createTimezoneMenuKeyboard creates the timezone selection menu
func createTimezoneMenuKeyboard() *api.TgInlineKeyboardMarkup {
	buttons := [][]api.TgInlineKeyboardButton{
		// Continent selection
		{
			{Text: "🌎 Americas", CallbackData: "/tz_americas"},
			{Text: "🌍 Europe", CallbackData: "/tz_europe"},
		},
		{
			{Text: "🌏 Asia", CallbackData: "/tz_asia"},
			{Text: "🌏 Australia", CallbackData: "/tz_australia"},
		},
		{
			{Text: "🌍 Africa", CallbackData: "/tz_africa"},
			{Text: "⏰ UTC/GMT", CallbackData: "/setgrouptimezone_UTC"},
		},
		// Back button
		{
			{Text: "⬅️ Back to Settings", CallbackData: callbackGroupSettings},
		},
	}

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// createAmericasTimezoneKeyboard creates timezone selection for Americas
func createAmericasTimezoneKeyboard() *api.TgInlineKeyboardMarkup {
	buttons := [][]api.TgInlineKeyboardButton{
		{
			{Text: "🗽 New York", CallbackData: "/setgrouptimezone_America/New_York"},
			{Text: "🌁 Los Angeles", CallbackData: "/setgrouptimezone_America/Los_Angeles"},
		},
		{
			{Text: "🏔️ Denver", CallbackData: "/setgrouptimezone_America/Denver"},
			{Text: "🌆 Chicago", CallbackData: "/setgrouptimezone_America/Chicago"},
		},
		{
			{Text: "🏙️ Toronto", CallbackData: "/setgrouptimezone_America/Toronto"},
			{Text: "🌮 Mexico City", CallbackData: "/setgrouptimezone_America/Mexico_City"},
		},
		{
			{Text: "🌴 São Paulo", CallbackData: "/setgrouptimezone_America/Sao_Paulo"},
			{Text: "🏔️ Buenos Aires", CallbackData: "/setgrouptimezone_America/Buenos_Aires"},
		},
		{
			{Text: "⬅️ Back", CallbackData: callbackTimezoneMenu},
		},
	}

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// createEuropeTimezoneKeyboard creates timezone selection for Europe
func createEuropeTimezoneKeyboard() *api.TgInlineKeyboardMarkup {
	buttons := [][]api.TgInlineKeyboardButton{
		{
			{Text: "🇬🇧 London", CallbackData: "/setgrouptimezone_Europe/London"},
			{Text: "🇫🇷 Paris", CallbackData: "/setgrouptimezone_Europe/Paris"},
		},
		{
			{Text: "🇩🇪 Berlin", CallbackData: "/setgrouptimezone_Europe/Berlin"},
			{Text: "🇮🇹 Rome", CallbackData: "/setgrouptimezone_Europe/Rome"},
		},
		{
			{Text: "🇪🇸 Madrid", CallbackData: "/setgrouptimezone_Europe/Madrid"},
			{Text: "🇳🇱 Amsterdam", CallbackData: "/setgrouptimezone_Europe/Amsterdam"},
		},
		{
			{Text: "🇷🇺 Moscow", CallbackData: "/setgrouptimezone_Europe/Moscow"},
			{Text: "🇺🇦 Kyiv", CallbackData: "/setgrouptimezone_Europe/Kyiv"},
		},
		{
			{Text: "⬅️ Back", CallbackData: callbackTimezoneMenu},
		},
	}

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// createAsiaTimezoneKeyboard creates timezone selection for Asia
func createAsiaTimezoneKeyboard() *api.TgInlineKeyboardMarkup {
	buttons := [][]api.TgInlineKeyboardButton{
		{
			{Text: "🇯🇵 Tokyo", CallbackData: "/setgrouptimezone_Asia/Tokyo"},
			{Text: "🇨🇳 Shanghai", CallbackData: "/setgrouptimezone_Asia/Shanghai"},
		},
		{
			{Text: "🇮🇳 Kolkata", CallbackData: "/setgrouptimezone_Asia/Kolkata"},
			{Text: "🇦🇪 Dubai", CallbackData: "/setgrouptimezone_Asia/Dubai"},
		},
		{
			{Text: "🇸🇬 Singapore", CallbackData: "/setgrouptimezone_Asia/Singapore"},
			{Text: "🇭🇰 Hong Kong", CallbackData: "/setgrouptimezone_Asia/Hong_Kong"},
		},
		{
			{Text: "🇰🇷 Seoul", CallbackData: "/setgrouptimezone_Asia/Seoul"},
			{Text: "🇮🇩 Jakarta", CallbackData: "/setgrouptimezone_Asia/Jakarta"},
		},
		{
			{Text: "⬅️ Back", CallbackData: callbackTimezoneMenu},
		},
	}

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}
}

// handleSetGroupLimitCallback handles group limit button presses
func handleSetGroupLimitCallback(callbackQuery *response.TgCallbackQuery) {
	// Extract limit value from callback data
	parts := strings.Split(callbackQuery.Data, "_")
	if len(parts) != 2 {
		return
	}

	limitStr := parts[1]

	// Handle custom limit
	if limitStr == "custom" {
		customMsg := payload.TgPlSendMessage{
			ChatId:    callbackQuery.Message.Chat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      "⚙️ <b>Set Custom Group Limit</b>\n\nTo set a custom limit, use the command:\n\n<code>/setgrouplimit [number]</code>\n\n<b>Examples:</b>\n• <code>/setgrouplimit 15</code> (15 items per day)\n• <code>/setgrouplimit 50</code> (50 items per day)\n• <code>/setgrouplimit 100</code> (100 items per day)",
		}
		message.NewSendMessage(customMsg)
		return
	}

	// Parse limit value
	limitValue, err := strconv.Atoi(limitStr)
	if err != nil {
		return
	}

	// Set the group limit
	err = services.SetGroupMediaLimit(callbackQuery.Message.Chat.Id, callbackQuery.Message.Chat.Title, limitValue)
	if err != nil {
		log.Printf("Error setting group limit: %v", err)
		return
	}

	// Send success message
	var successText string
	if limitValue == 0 {
		removedStatus := removedGroupLimitStatus(callbackQuery.Message.Chat.Id)
		successText = fmt.Sprintf("✅ <b>Group limit removed!</b>\n\n%s", removedStatus)
	} else {
		successText = fmt.Sprintf("✅ <b>Group limit updated!</b>\n\n🔒 New limit: %d media items per day\n📋 Applied to all users without individual limits", limitValue)
	}

	isInForce := isLimitInForce(callbackQuery.Message.Chat.Id, anyUserID)
	successText += limitDeleteRightNoteFor(callbackQuery.Message.Chat.Id, isInForce)

	// Send success message with updated keyboard
	newMsg := payload.TgPlSendMessage{
		ChatId:      callbackQuery.Message.Chat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        successText,
		ReplyMarkup: createGroupSettingsKeyboard(),
	}
	message.NewSendMessage(newMsg)
}

// handleTimezoneMenuCallback shows the timezone selection menu
func handleTimezoneMenuCallback(origChat *response.TgChat, origUser *response.TgUser) {
	timezoneMsg := payload.TgPlSendMessage{
		ChatId:      origChat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        "🌍 <b>Select Timezone Region</b>\n\nChoose your region to set the group timezone:",
		ReplyMarkup: createTimezoneMenuKeyboard(),
	}

	message.NewSendMessage(timezoneMsg)
}

// handleTimezoneRegionCallback shows timezones for a specific region
func handleTimezoneRegionCallback(callbackQuery *response.TgCallbackQuery) {
	region := strings.TrimPrefix(callbackQuery.Data, callbackTimezoneRegionPrefix)

	var keyboard *api.TgInlineKeyboardMarkup
	var regionName string

	switch region {
	case "americas":
		keyboard = createAmericasTimezoneKeyboard()
		regionName = "Americas"
	case "europe":
		keyboard = createEuropeTimezoneKeyboard()
		regionName = "Europe"
	case "asia":
		keyboard = createAsiaTimezoneKeyboard()
		regionName = "Asia"
	case "australia":
		// Create Australia keyboard (simplified for now)
		keyboard = &api.TgInlineKeyboardMarkup{
			InlineKeyboard: [][]api.TgInlineKeyboardButton{
				{
					{Text: "🇦🇺 Sydney", CallbackData: "/setgrouptimezone_Australia/Sydney"},
					{Text: "🇦🇺 Melbourne", CallbackData: "/setgrouptimezone_Australia/Melbourne"},
				},
				{
					{Text: "🇦🇺 Perth", CallbackData: "/setgrouptimezone_Australia/Perth"},
					{Text: "🇦🇺 Brisbane", CallbackData: "/setgrouptimezone_Australia/Brisbane"},
				},
				{
					{Text: "⬅️ Back", CallbackData: callbackTimezoneMenu},
				},
			},
		}
		regionName = "Australia"
	case "africa":
		// Create Africa keyboard (simplified for now)
		keyboard = &api.TgInlineKeyboardMarkup{
			InlineKeyboard: [][]api.TgInlineKeyboardButton{
				{
					{Text: "🇿🇦 Johannesburg", CallbackData: "/setgrouptimezone_Africa/Johannesburg"},
					{Text: "🇪🇬 Cairo", CallbackData: "/setgrouptimezone_Africa/Cairo"},
				},
				{
					{Text: "🇳🇬 Lagos", CallbackData: "/setgrouptimezone_Africa/Lagos"},
					{Text: "🇰🇪 Nairobi", CallbackData: "/setgrouptimezone_Africa/Nairobi"},
				},
				{
					{Text: "⬅️ Back", CallbackData: callbackTimezoneMenu},
				},
			},
		}
		regionName = "Africa"
	default:
		return
	}

	regionMsg := payload.TgPlSendMessage{
		ChatId:      callbackQuery.Message.Chat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        fmt.Sprintf("🌍 <b>%s Timezones</b>\n\nSelect your timezone:", regionName),
		ReplyMarkup: keyboard,
	}

	message.NewSendMessage(regionMsg)
}

// handleSetTimezoneCallback sets the group timezone
func handleSetTimezoneCallback(callbackQuery *response.TgCallbackQuery) {
	// Extract timezone from callback data
	timezone := strings.TrimPrefix(callbackQuery.Data, callbackSetTimezonePrefix)

	// Set the group timezone
	err := services.SetGroupTimezone(callbackQuery.Message.Chat.Id, callbackQuery.Message.Chat.Title, timezone)
	if err != nil {
		log.Printf("Error setting group timezone: %v", err)
		return
	}

	// Get current time in the new timezone
	loc := loadTimezoneWithFallback(timezone)
	currentTime := time.Now().In(loc)

	// Send success message
	successText := fmt.Sprintf("✅ <b>Timezone Updated!</b>\n\n🌍 New timezone: %s\n🕐 Current time: %s\n\n⏰ Daily limits will now reset at midnight in this timezone.",
		timezone,
		currentTime.Format("15:04:05 MST"))

	successMsg := payload.TgPlSendMessage{
		ChatId:      callbackQuery.Message.Chat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        successText,
		ReplyMarkup: createGroupSettingsKeyboard(),
	}

	message.NewSendMessage(successMsg)
}

// answerCallbackQuery sends an answer to a callback query
func answerCallbackQuery(callbackQueryId string) {
	message.NewAnswerCallbackQuery(payload.TgPlAnswerCallbackQuery{
		CallbackQueryId: callbackQueryId,
	})
}

// shouldEnforceLimit checks if a user has exceeded their daily media limit
func shouldEnforceLimit(userID int64, chatID int64, username string, messageID int) bool {
	// Get user's effective limit
	limit, _, err := services.GetEffectiveUserLimit(userID, chatID)
	if err != nil {
		log.Printf("Error getting user limit: %v", err)
		return false // Don't block on error
	}

	// No limit set - allow processing
	if limit == 0 {
		return false
	}

	// Check current usage
	dailyCount, err := services.GetDailyMediaCount(userID, chatID)
	if err != nil {
		log.Printf("Error getting daily media count: %v", err)
		return false // Don't block on error
	}

	// User has exceeded limit
	if dailyCount >= limit {
		log.Printf("🚫 User %d has exceeded daily limit (%d/%d)", userID, dailyCount, limit)

		// Delete the message that triggered the limit
		deleteOverLimitMessage(chatID, messageID)

		// Get reset time information
		resetTime, timeUntilReset, err := services.GetTimezoneAwareResetTime(chatID)
		if err != nil {
			log.Printf("Error getting reset time: %v", err)
			timeUntilReset = 0
		}

		// Build notification message
		var notificationText strings.Builder
		notificationText.WriteString(fmt.Sprintf("🚫 @%s, you've reached your daily media limit!\n\n", username))
		notificationText.WriteString(fmt.Sprintf("📊 <b>Daily Limit:</b> %d media items\n", limit))
		notificationText.WriteString(fmt.Sprintf("🔴 <b>Status:</b> Limit reached (%d/%d)\n", dailyCount, limit))

		if timeUntilReset > 0 {
			notificationText.WriteString(fmt.Sprintf("⏰ <b>Resets in:</b> %s\n", formatDuration(timeUntilReset)))
			notificationText.WriteString(fmt.Sprintf("📅 <b>Reset time:</b> %s\n", resetTime.Format("15:04 MST")))
		}

		// Send notification
		notificationMsg := payload.TgPlSendMessage{
			ChatId:              chatID,
			ParseMode:           payload.ParseModeHTML,
			Text:                notificationText.String(),
			DisableNotification: true,
		}
		message.NewSendMessage(notificationMsg)

		return true // Block processing
	}

	return false // Allow processing
}

// trackMediaSent records that a media item was successfully sent
func trackMediaSent(userID int64, username string, chatID int64, chatTitle string, url string, mediaType string) {
	// Determine platform from URL
	platform := getPlatformFromURL(url)

	// Record the media stat
	err := services.RecordMediaStat(userID, username, chatID, chatTitle, platform, mediaType, url)
	if err != nil {
		log.Printf("Error recording media stat: %v", err)
	} else {
		log.Printf("📊 Recorded media stat: user=%d, platform=%s, type=%s", userID, platform, mediaType)
	}
}

// getPlatformFromURL names the platform of a URL for stats.
func getPlatformFromURL(url string) string {
	result := detectPlatformFromUrl(url)

	if result == "" {
		result = statsPlatformUnknown
	}

	return result
}

// statsPlatformUnknown is the stats platform of a URL no platform matches.
const statsPlatformUnknown = "unknown"

// Platform Settings Functions

// createPlatformSettingsKeyboard creates the interactive keyboard for platform settings
func createPlatformSettingsKeyboard(chatID int64) (*api.TgInlineKeyboardMarkup, error) {
	// Get current platform settings
	platformSettings, err := services.GetChatPlatformSettings(chatID)
	if err != nil {
		return nil, err
	}

	platforms := chatSettingsPlatforms()

	var buttons [][]api.TgInlineKeyboardButton

	// Create platform toggle buttons (2 per row)
	for i := 0; i < len(platforms); i += 2 {
		var row []api.TgInlineKeyboardButton

		for j := 0; j < 2 && i+j < len(platforms); j++ {
			platform := platforms[i+j]
			enabled := platformSettings[platform.Key]

			status := "❌"
			if enabled {
				status = "✅"
			}

			button := api.TgInlineKeyboardButton{
				Text:         fmt.Sprintf("%s %s %s", platform.Emoji, platform.Name, status),
				CallbackData: fmt.Sprintf("/toggle_platform_%s", platform.Key),
			}
			row = append(row, button)
		}
		buttons = append(buttons, row)
	}

	// Add control buttons
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "✅ Enable All", CallbackData: callbackPlatformEnableAll},
		{Text: "❌ Disable All", CallbackData: callbackPlatformDisableAll},
	})

	// Add back button
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "⬅️ Back to Group Settings", CallbackData: callbackGroupSettings},
	})

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: buttons,
	}, nil
}

// handlePlatformSettingsCallback handles the platform settings menu
func handlePlatformSettingsCallback(origChat *response.TgChat, origUser *response.TgUser, messageId int) {
	log.Printf("📱 Admin %d opened platform settings in chat %d", origUser.Id, origChat.Id)

	// Initialize settings if not exist
	services.InitializeChatSettings(origChat.Id)

	// Get platform settings
	platformSettings, err := services.GetChatPlatformSettings(origChat.Id)
	if err != nil {
		log.Printf("Error getting platform settings: %v", err)
		return
	}

	// Count enabled/disabled platforms
	enabled, disabled := 0, 0
	for _, isEnabled := range platformSettings {
		if isEnabled {
			enabled++
		} else {
			disabled++
		}
	}

	// Build settings message
	var settingsText strings.Builder
	settingsText.WriteString("📱 <b>Platform Settings</b>\n")
	settingsText.WriteString(fmt.Sprintf("<i>Chat: %s</i>\n\n", html.EscapeString(origChat.Title)))
	settingsText.WriteString("🎯 <b>Configure which social media platforms the bot should process in this chat.</b>\n\n")
	settingsText.WriteString(fmt.Sprintf("📊 <b>Status:</b> %d enabled, %d disabled\n\n", enabled, disabled))
	settingsText.WriteString("💡 <i>Click platform buttons below to toggle on/off</i>")

	// Create keyboard
	keyboard, err := createPlatformSettingsKeyboard(origChat.Id)
	if err != nil {
		log.Printf("Error creating platform settings keyboard: %v", err)
		return
	}

	settingsMsg := payload.TgPlSendMessage{
		ChatId:      origChat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        settingsText.String(),
		ReplyMarkup: keyboard,
	}

	message.NewSendMessage(settingsMsg)
}

// handleTogglePlatformCallback handles individual platform toggle
func handleTogglePlatformCallback(callbackQuery response.TgCallbackQuery) {
	// Extract platform from callback data
	platform := strings.TrimPrefix(callbackQuery.Data, callbackTogglePlatformPrefix)
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	log.Printf("📱 User %d toggling platform %s in chat %d", userID, platform, chatID)

	// Get current setting
	currentSetting := services.IsPlatformEnabledForChat(chatID, platform)
	newSetting := !currentSetting

	// Update platform setting
	err := services.SetChatPlatformEnabled(chatID, platform, newSetting)
	if err != nil {
		log.Printf("Error updating platform setting: %v", err)
		return
	}

	// Refresh the platform settings menu
	handlePlatformSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// handlePlatformEnableAllCallback enables all platforms
func handlePlatformEnableAllCallback(callbackQuery response.TgCallbackQuery) {
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	log.Printf("📱 User %d enabling all platforms in chat %d", userID, chatID)

	platforms := settings.PlatformIDs()

	for _, platform := range platforms {
		err := services.SetChatPlatformEnabled(chatID, platform, true)
		if err != nil {
			log.Printf("Error enabling platform %s: %v", platform, err)
		}
	}

	// Refresh the platform settings menu
	handlePlatformSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// handlePlatformDisableAllCallback disables all platforms
func handlePlatformDisableAllCallback(callbackQuery response.TgCallbackQuery) {
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	log.Printf("📱 User %d disabling all platforms in chat %d", userID, chatID)

	platforms := settings.PlatformIDs()

	for _, platform := range platforms {
		err := services.SetChatPlatformEnabled(chatID, platform, false)
		if err != nil {
			log.Printf("Error disabling platform %s: %v", platform, err)
		}
	}

	// Refresh the platform settings menu
	handlePlatformSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// Description Settings Functions

// handleDescriptionSettingsCallback handles the description settings menu
func handleDescriptionSettingsCallback(origChat *response.TgChat, origUser *response.TgUser, messageId int) {
	log.Printf("📝 User %d accessing description settings in chat %d", origUser.Id, origChat.Id)

	// Create keyboard
	keyboard, err := createDescriptionSettingsKeyboard(origChat.Id)
	if err != nil {
		log.Printf("Error creating description settings keyboard: %v", err)
		return
	}

	// Get current settings for message
	descriptionSettings, err := services.GetChatDescriptionSettings(origChat.Id)
	if err != nil {
		log.Printf("Error getting description settings: %v", err)
		descriptionSettings = make(map[string]bool)
	}

	// Count enabled/disabled descriptions
	enabled := 0
	disabled := 0
	platforms := settings.PlatformIDs()

	for _, platform := range platforms {
		if isEnabled, exists := descriptionSettings[platform]; !exists || isEnabled {
			enabled++ // Default to enabled if not set
		} else {
			disabled++
		}
	}

	// Build settings message
	var settingsText strings.Builder
	settingsText.WriteString("📝 <b>Description Settings</b>\n")
	settingsText.WriteString(fmt.Sprintf("<i>Chat: %s</i>\n\n", html.EscapeString(origChat.Title)))
	settingsText.WriteString("🎯 <b>Configure whether to show text descriptions/captions for each platform.</b>\n\n")
	settingsText.WriteString("💡 <b>Enabled:</b> Shows full descriptions with media\n")
	settingsText.WriteString("🔇 <b>Disabled:</b> Shows only media + author info\n\n")
	settingsText.WriteString(fmt.Sprintf("📊 <b>Status:</b> %d showing descriptions, %d minimal\n\n", enabled, disabled))
	settingsText.WriteString("💡 <i>Click platform buttons below to toggle description visibility</i>")

	// Create message payload
	msgPayload := payload.TgPlSendMessage{
		ChatId:              origChat.Id,
		ParseMode:           payload.ParseModeHTML,
		Text:                settingsText.String(),
		ReplyMarkup:         keyboard,
		DisableNotification: true,
	}

	// Send message
	message.NewSendMessage(msgPayload)
}

// createDescriptionSettingsKeyboard creates the keyboard for description settings
func createDescriptionSettingsKeyboard(chatID int64) (*api.TgInlineKeyboardMarkup, error) {
	// Get current description settings
	descriptionSettings, err := services.GetChatDescriptionSettings(chatID)
	if err != nil {
		log.Printf("Error getting description settings: %v", err)
		descriptionSettings = make(map[string]bool)
	}

	platforms := chatSettingsPlatforms()

	var rows [][]api.TgInlineKeyboardButton

	// Create platform toggle buttons (2 per row)
	for i := 0; i < len(platforms); i += 2 {
		var row []api.TgInlineKeyboardButton

		// First platform in row
		platform1 := platforms[i]
		enabled1 := true // Default to enabled
		if isEnabled, exists := descriptionSettings[platform1.Key]; exists {
			enabled1 = isEnabled
		}
		status1 := "✅"
		if !enabled1 {
			status1 = "🔇"
		}

		button1 := api.TgInlineKeyboardButton{
			Text:         fmt.Sprintf("%s %s %s", platform1.Emoji, platform1.Name, status1),
			CallbackData: callbackToggleDescriptionPrefix + platform1.Key,
		}
		row = append(row, button1)

		// Second platform in row (if exists)
		if i+1 < len(platforms) {
			platform2 := platforms[i+1]
			enabled2 := true // Default to enabled
			if isEnabled, exists := descriptionSettings[platform2.Key]; exists {
				enabled2 = isEnabled
			}
			status2 := "✅"
			if !enabled2 {
				status2 = "🔇"
			}

			button2 := api.TgInlineKeyboardButton{
				Text:         fmt.Sprintf("%s %s %s", platform2.Emoji, platform2.Name, status2),
				CallbackData: callbackToggleDescriptionPrefix + platform2.Key,
			}
			row = append(row, button2)
		}

		rows = append(rows, row)
	}

	// Add bulk action buttons
	rows = append(rows, []api.TgInlineKeyboardButton{
		{Text: "✅ Enable All Descriptions", CallbackData: callbackDescriptionEnableAll},
		{Text: "🔇 Disable All Descriptions", CallbackData: callbackDescriptionDisableAll},
	})

	// Add back button
	rows = append(rows, []api.TgInlineKeyboardButton{
		{Text: "🔙 Back to Settings", CallbackData: "/start"},
	})

	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: rows,
	}, nil
}

// handleToggleDescriptionCallback handles individual description toggle
func handleToggleDescriptionCallback(callbackQuery response.TgCallbackQuery) {
	// Extract platform from callback data
	platform := strings.TrimPrefix(callbackQuery.Data, callbackToggleDescriptionPrefix)
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	// Get current state
	currentState := services.IsDescriptionEnabledForChat(chatID, platform)
	newState := !currentState

	// Toggle setting
	err := services.SetChatDescriptionEnabled(chatID, platform, newState)
	if err != nil {
		log.Printf("Error toggling description for platform %s: %v", platform, err)
		return
	}

	action := "enabled"
	if !newState {
		action = "disabled"
	}
	log.Printf("📝 User %d %s descriptions for %s in chat %d", userID, action, platform, chatID)

	// Refresh the description settings menu
	handleDescriptionSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// handleDescriptionEnableAllCallback enables descriptions for all platforms
func handleDescriptionEnableAllCallback(callbackQuery response.TgCallbackQuery) {
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	log.Printf("📝 User %d enabling descriptions for all platforms in chat %d", userID, chatID)

	platforms := settings.PlatformIDs()

	for _, platform := range platforms {
		err := services.SetChatDescriptionEnabled(chatID, platform, true)
		if err != nil {
			log.Printf("Error enabling descriptions for platform %s: %v", platform, err)
		}
	}

	// Refresh the description settings menu
	handleDescriptionSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// handleDescriptionDisableAllCallback disables descriptions for all platforms
func handleDescriptionDisableAllCallback(callbackQuery response.TgCallbackQuery) {
	chatID := callbackQuery.Message.Chat.Id
	userID := callbackQuery.From.Id

	log.Printf("📝 User %d disabling descriptions for all platforms in chat %d", userID, chatID)

	platforms := settings.PlatformIDs()

	for _, platform := range platforms {
		err := services.SetChatDescriptionEnabled(chatID, platform, false)
		if err != nil {
			log.Printf("Error disabling descriptions for platform %s: %v", platform, err)
		}
	}

	// Refresh the description settings menu
	handleDescriptionSettingsCallback(&callbackQuery.Message.Chat, &callbackQuery.From, callbackQuery.Message.MessageId)
}

// guessChatAction picks the appropriate Telegram chat action based on the URL
func guessChatAction(url string) string {
	// Threads: could be text, photos or video
	result := payload.ChatActionTyping
	isThreads := services.IsThreadsURL(url)

	if isThreads == false {
		result = guessOtherChatAction(url)
	}

	return result
}

// guessOtherChatAction picks the chat action of the platforms other than Threads.
func guessOtherChatAction(url string) string {
	// Photo URLs
	if strings.Contains(url, "/p/") || strings.Contains(url, "/photo/") {
		return payload.ChatActionUploadPhoto
	}

	// Reddit: could be text, image, or video — use typing since we don't know yet
	if strings.Contains(url, "reddit.com") {
		return payload.ChatActionTyping
	}

	// YouTube is always video
	if strings.Contains(url, "youtube.com") || strings.Contains(url, "youtu.be") {
		return payload.ChatActionUploadVideo
	}

	// TikTok is mostly video
	if strings.Contains(url, "tiktok.com") {
		return payload.ChatActionUploadVideo
	}

	// Instagram stories/reels are video
	if strings.Contains(url, "/reel/") || strings.Contains(url, "/reels/") || strings.Contains(url, "/stories/") {
		return payload.ChatActionUploadVideo
	}

	// 9GAG is mostly images
	if strings.Contains(url, "9gag.com") {
		return payload.ChatActionUploadPhoto
	}

	// Default to upload_video for other platforms
	return payload.ChatActionUploadVideo
}

// isOwner checks if the user is the bot owner
func isOwner(userID int) bool {
	adminUserID := config.GetAdminUserID()

	return (adminUserID != 0) && (int64(userID) == adminUserID)
}

// editMessage edits an existing message using editMessageText API
func editMessage(chatID int64, messageID int, text string, keyboard *api.TgInlineKeyboardMarkup) {
	editPayload := payload.TgPlEditMessageText{
		ChatId:    chatID,
		MessageId: messageID,
		Text:      text,
		ParseMode: payload.ParseModeHTML,
	}

	if keyboard != nil {
		editPayload.ReplyMarkup = keyboard
	}

	message.NewEditMessageText(editPayload)
}

// handleOwnerCommand handles /owner command - shows owner-only panel
func handleOwnerCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if !isOwner(origUser.Id) {
		return
	}

	text := "🔧 <b>Owner Panel</b>\n\nChoose an action:"
	keyboard := createOwnerMenuKeyboard()

	msg := payload.TgPlSendMessage{
		ChatId:      origChat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        text,
		ReplyMarkup: keyboard,
	}

	message.NewSendMessage(msg)
}

// handleAdminCommand handles /admin command - shows group admin panel
func handleAdminCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if origChat.Type == "private" {
		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      "This command is only available in group chats.",
		}

		message.NewSendMessage(msg)
		return
	}

	text := "👥 <b>Group Admin Panel</b>\n\nManage group settings:"
	keyboard := &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "⚙️ Set User Limit", CallbackData: callbackSetLimitStart},
				{Text: "🌍 Set Timezone", CallbackData: callbackTimezoneMenu},
			},
			{
				{Text: "📊 Group Stats", CallbackData: "/stats today"},
				{Text: "🔧 Platform Settings", CallbackData: callbackPlatformSettings},
			},
			{
				{Text: "📝 Description Settings", CallbackData: callbackDescriptionSettings},
				{Text: "🏢 Group Settings", CallbackData: callbackGroupSettings},
			},
		},
	}

	msg := payload.TgPlSendMessage{
		ChatId:      origChat.Id,
		ParseMode:   payload.ParseModeHTML,
		Text:        text,
		ReplyMarkup: keyboard,
	}

	message.NewSendMessage(msg)
}

// createOwnerMenuKeyboard creates the owner panel keyboard
func createOwnerMenuKeyboard() *api.TgInlineKeyboardMarkup {
	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "📝 Blog Posts", CallbackData: "/owner_blog"},
				{Text: "📢 Broadcast", CallbackData: "/owner_broadcast"},
			},
			{
				{Text: "🐞 Reports", CallbackData: "/owner_reports"},
				{Text: starsPaymentsButtonText, CallbackData: starsPaymentsCallback},
			},
			{
				{Text: "📊 Admin Stats", CallbackData: "/owner_adminstats"},
				{Text: "📋 Admin Chats", CallbackData: "/owner_adminchats"},
			},
		},
	}
}

// handleOwnerCallback routes owner-related callback queries
func handleOwnerCallback(callbackQuery *response.TgCallbackQuery) {
	if !isOwner(callbackQuery.From.Id) {
		return
	}

	chatID := callbackQuery.Message.Chat.Id
	messageID := callbackQuery.Message.MessageId

	ownerAction := callbackQuery.Data

	// The Stars payments screens carry a payment key; one case handles them.
	if isStarsPaymentsCallback(ownerAction) == true {
		ownerAction = starsPaymentsCallback
	}

	switch ownerAction {
	case starsPaymentsCallback:
		handleStarsPaymentsCallback(callbackQuery)
	case "/owner":
		text := "🔧 <b>Owner Panel</b>\n\nChoose an action:"

		editMessage(chatID, messageID, text, createOwnerMenuKeyboard())
	case "/owner_blog":
		showBlogList(chatID, messageID)
	case "/owner_broadcast":
		showBroadcastPostList(chatID, messageID)
	case "/owner_reports":
		handleReportsCallback(chatID, messageID)
	case "/owner_adminstats":
		fakeMessage := response.TgMessage{
			MessageId: messageID,
			From:      callbackQuery.From,
			Chat:      callbackQuery.Message.Chat,
			Text:      "/adminstats all",
			Date:      int(time.Now().Unix()),
		}

		handleAdminStatsCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	case "/owner_adminchats":
		fakeMessage := response.TgMessage{
			MessageId: messageID,
			From:      callbackQuery.From,
			Chat:      callbackQuery.Message.Chat,
			Text:      "/adminstats chats all",
			Date:      int(time.Now().Unix()),
		}

		handleAdminStatsCommand(&fakeMessage, &callbackQuery.Message.Chat, &callbackQuery.From)
	}
}

// showBlogList shows all blog posts with management buttons
func showBlogList(chatID int64, messageID int) {
	posts, err := services.GetAllBlogPosts()
	if err != nil {
		log.Printf("❌ Failed to get blog posts: %v", err)
		return
	}

	var text strings.Builder
	text.WriteString("📝 <b>Blog Posts</b>\n\n")

	if len(posts) == 0 {
		text.WriteString("<i>No blog posts yet.</i>\n")
	}

	for i, post := range posts {
		status := "📝"

		if post.Published {
			status = "✅"
		}

		text.WriteString(fmt.Sprintf("%d. %s <b>%s</b>\n", i+1, status, html.EscapeString(post.Title)))
	}

	buttons := [][]api.TgInlineKeyboardButton{}

	// Add view buttons for each post
	for _, post := range posts {
		label := post.Title
		if len(label) > 30 {
			label = label[:30] + "..."
		}

		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: fmt.Sprintf("👁 %s", label), CallbackData: fmt.Sprintf("/blog_view_%d", post.ID)},
		})
	}

	// Add New Post and Back buttons
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "➕ Add New Post", CallbackData: "/blog_add"},
	})
	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "⬅️ Back to Owner", CallbackData: "/owner"},
	})

	keyboard := &api.TgInlineKeyboardMarkup{InlineKeyboard: buttons}

	editMessage(chatID, messageID, text.String(), keyboard)
}

// handleBlogCallback routes blog-related callback queries
func handleBlogCallback(callbackQuery *response.TgCallbackQuery) {
	if !isOwner(callbackQuery.From.Id) {
		return
	}

	chatID := callbackQuery.Message.Chat.Id
	messageID := callbackQuery.Message.MessageId
	data := callbackQuery.Data

	if data == "/blog_add" {
		handleBlogAdd(chatID, messageID, int64(callbackQuery.From.Id))
		return
	}

	if strings.HasPrefix(data, "/blog_view_") {
		idStr := strings.TrimPrefix(data, "/blog_view_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		showBlogPost(chatID, messageID, id)
		return
	}

	if strings.HasPrefix(data, "/blog_edit_") {
		idStr := strings.TrimPrefix(data, "/blog_edit_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		handleBlogEditStart(chatID, messageID, int64(callbackQuery.From.Id), id)
		return
	}

	if strings.HasPrefix(data, "/blog_toggle_") {
		idStr := strings.TrimPrefix(data, "/blog_toggle_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		handleBlogToggle(chatID, messageID, id)
		return
	}

	if strings.HasPrefix(data, "/blog_delete_confirm_") {
		idStr := strings.TrimPrefix(data, "/blog_delete_confirm_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		handleBlogDeleteConfirm(chatID, messageID, id)
		return
	}

	if strings.HasPrefix(data, "/blog_delete_") {
		idStr := strings.TrimPrefix(data, "/blog_delete_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		handleBlogDeletePrompt(chatID, messageID, id)
		return
	}
}

// showBlogPost shows a single blog post with action buttons
func showBlogPost(chatID int64, messageID int, postID int) {
	post, err := services.GetBlogPost(postID)
	if err != nil {
		log.Printf("❌ Blog post %d not found: %v", postID, err)
		return
	}

	status := "📝 Draft"

	if post.Published {
		status = "✅ Published"
	}

	var text strings.Builder
	text.WriteString(fmt.Sprintf("📝 <b>%s</b>\n", html.EscapeString(post.Title)))
	text.WriteString(fmt.Sprintf("Status: %s\n", status))
	text.WriteString(fmt.Sprintf("Created: %s\n", post.CreatedAt.Format("2006-01-02 15:04")))
	text.WriteString(fmt.Sprintf("Updated: %s\n\n", post.UpdatedAt.Format("2006-01-02 15:04")))
	text.WriteString("━━━━━━━━━━━━━━━━━━━━\n\n")
	text.WriteString(post.Content)

	toggleLabel := "✅ Publish"
	if post.Published {
		toggleLabel = "📝 Unpublish"
	}

	keyboard := &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "✏️ Edit", CallbackData: fmt.Sprintf("/blog_edit_%d", postID)},
				{Text: toggleLabel, CallbackData: fmt.Sprintf("/blog_toggle_%d", postID)},
			},
			{
				{Text: "🗑 Delete", CallbackData: fmt.Sprintf("/blog_delete_%d", postID)},
			},
			{
				{Text: "⬅️ Back to Blog List", CallbackData: "/owner_blog"},
			},
		},
	}

	editMessage(chatID, messageID, text.String(), keyboard)
}

// handleBlogAdd starts the blog post creation flow
func handleBlogAdd(chatID int64, messageID int, userID int64) {
	services.SetAdminState(userID, &services.AdminState{
		Step: services.StepBlogAddTitle,
	})

	text := "📝 <b>New Blog Post</b>\n\nSend me the <b>title</b> for the new post.\n\n<i>Type /cancel to cancel.</i>"

	editMessage(chatID, messageID, text, nil)
}

// handleBlogEditStart starts the blog post editing flow
func handleBlogEditStart(chatID int64, messageID int, userID int64, postID int) {
	post, err := services.GetBlogPost(postID)
	if err != nil {
		return
	}

	services.SetAdminState(userID, &services.AdminState{
		Step:   services.StepBlogEditTitle,
		BlogID: postID,
	})

	text := fmt.Sprintf("✏️ <b>Edit Blog Post</b>\n\nCurrent title: <b>%s</b>\n\nSend me the new <b>title</b>, or send <code>.</code> to keep the current one.\n\n<i>Type /cancel to cancel.</i>",
		html.EscapeString(post.Title))

	editMessage(chatID, messageID, text, nil)
}

// handleBlogToggle toggles the published status of a blog post
func handleBlogToggle(chatID int64, messageID int, postID int) {
	err := services.ToggleBlogPostPublished(postID)
	if err != nil {
		log.Printf("❌ Failed to toggle blog post %d: %v", postID, err)
		return
	}

	showBlogPost(chatID, messageID, postID)
}

// handleBlogDeletePrompt shows a delete confirmation
func handleBlogDeletePrompt(chatID int64, messageID int, postID int) {
	post, err := services.GetBlogPost(postID)
	if err != nil {
		return
	}

	text := fmt.Sprintf("🗑 <b>Delete Blog Post?</b>\n\n<b>%s</b>\n\nThis action cannot be undone.", html.EscapeString(post.Title))

	keyboard := &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "🗑 Yes, Delete", CallbackData: fmt.Sprintf("/blog_delete_confirm_%d", postID)},
				{Text: "⬅️ Cancel", CallbackData: fmt.Sprintf("/blog_view_%d", postID)},
			},
		},
	}

	editMessage(chatID, messageID, text, keyboard)
}

// handleBlogDeleteConfirm executes blog post deletion
func handleBlogDeleteConfirm(chatID int64, messageID int, postID int) {
	err := services.DeleteBlogPost(postID)
	if err != nil {
		log.Printf("❌ Failed to delete blog post %d: %v", postID, err)
		return
	}

	showBlogList(chatID, messageID)
}

// handleAdminStateInput handles text input when an admin state is active
// Returns true if the input was handled (caller should stop processing)
func handleAdminStateInput(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) bool {
	state := services.GetAdminState(int64(origUser.Id))
	if state == nil {
		return false
	}

	// Handle /cancel
	if origMessage.Text == "/cancel" {
		services.ClearAdminState(int64(origUser.Id))

		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      "❌ Operation cancelled.",
		}

		message.NewSendMessage(msg)
		return true
	}

	switch state.Step {
	case services.StepBlogAddTitle:
		state.TempTitle = origMessage.Text
		state.Step = services.StepBlogAddContent
		services.SetAdminState(int64(origUser.Id), state)

		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("📝 Title: <b>%s</b>\n\nNow send me the <b>content</b> for the post.\nYou can use HTML formatting.\n\n<i>Type /cancel to cancel.</i>", html.EscapeString(state.TempTitle)),
		}

		message.NewSendMessage(msg)
		return true

	case services.StepBlogAddContent:
		id, err := services.CreateBlogPost(state.TempTitle, origMessage.Text)
		services.ClearAdminState(int64(origUser.Id))

		if err != nil {
			log.Printf("❌ Failed to create blog post: %v", err)

			msg := payload.TgPlSendMessage{
				ChatId:    origChat.Id,
				ParseMode: payload.ParseModeHTML,
				Text:      fmt.Sprintf("❌ Failed to create post: %v", err),
			}

			message.NewSendMessage(msg)
			return true
		}

		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("✅ Blog post <b>#%d</b> created!\n\nUse /owner to manage your posts.", id),
		}

		message.NewSendMessage(msg)
		return true

	case services.StepBlogEditTitle:
		title := origMessage.Text
		if title == "." {
			post, err := services.GetBlogPost(state.BlogID)
			if err != nil {
				services.ClearAdminState(int64(origUser.Id))
				return true
			}

			title = post.Title
		}

		state.TempTitle = title
		state.Step = services.StepBlogEditContent
		services.SetAdminState(int64(origUser.Id), state)

		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("✏️ Title: <b>%s</b>\n\nNow send me the new <b>content</b>, or send <code>.</code> to keep the current content.\n\n<i>Type /cancel to cancel.</i>", html.EscapeString(title)),
		}

		message.NewSendMessage(msg)
		return true

	case services.StepBlogEditContent:
		content := origMessage.Text
		if content == "." {
			post, err := services.GetBlogPost(state.BlogID)
			if err != nil {
				services.ClearAdminState(int64(origUser.Id))
				return true
			}

			content = post.Content
		}

		err := services.UpdateBlogPost(state.BlogID, state.TempTitle, content)
		blogID := state.BlogID
		services.ClearAdminState(int64(origUser.Id))

		if err != nil {
			log.Printf("❌ Failed to update blog post: %v", err)

			msg := payload.TgPlSendMessage{
				ChatId:    origChat.Id,
				ParseMode: payload.ParseModeHTML,
				Text:      fmt.Sprintf("❌ Failed to update post: %v", err),
			}

			message.NewSendMessage(msg)
			return true
		}

		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      fmt.Sprintf("✅ Blog post <b>#%d</b> updated!\n\nUse /owner to manage your posts.", blogID),
		}

		message.NewSendMessage(msg)
		return true
	}

	return false
}

// showBroadcastPostList shows published posts for broadcast selection
func showBroadcastPostList(chatID int64, messageID int) {
	posts, err := services.GetPublishedBlogPosts()
	if err != nil {
		log.Printf("❌ Failed to get published blog posts: %v", err)
		return
	}

	var text strings.Builder
	text.WriteString("📢 <b>Broadcast</b>\n\nSelect a published post to broadcast:\n\n")

	if len(posts) == 0 {
		text.WriteString("<i>No published posts. Create and publish a post in Blog first.</i>\n")
	}

	for i, post := range posts {
		text.WriteString(fmt.Sprintf("%d. <b>%s</b>\n", i+1, html.EscapeString(post.Title)))
	}

	buttons := [][]api.TgInlineKeyboardButton{}

	for _, post := range posts {
		label := post.Title
		if len(label) > 35 {
			label = label[:35] + "..."
		}

		buttons = append(buttons, []api.TgInlineKeyboardButton{
			{Text: fmt.Sprintf("📢 %s", label), CallbackData: fmt.Sprintf("/broadcast_preview_%d", post.ID)},
		})
	}

	buttons = append(buttons, []api.TgInlineKeyboardButton{
		{Text: "⬅️ Back to Owner", CallbackData: "/owner"},
	})

	keyboard := &api.TgInlineKeyboardMarkup{InlineKeyboard: buttons}

	editMessage(chatID, messageID, text.String(), keyboard)
}

// handleBroadcastCallback routes broadcast-related callback queries
func handleBroadcastCallback(callbackQuery *response.TgCallbackQuery) {
	if !isOwner(callbackQuery.From.Id) {
		return
	}

	chatID := callbackQuery.Message.Chat.Id
	messageID := callbackQuery.Message.MessageId
	data := callbackQuery.Data

	if strings.HasPrefix(data, "/broadcast_preview_") {
		idStr := strings.TrimPrefix(data, "/broadcast_preview_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		showBroadcastPreview(chatID, messageID, id)
		return
	}

	if strings.HasPrefix(data, "/broadcast_test_") {
		idStr := strings.TrimPrefix(data, "/broadcast_test_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		executeBroadcast(chatID, messageID, id, "test")
		return
	}

	if strings.HasPrefix(data, "/broadcast_users_") {
		idStr := strings.TrimPrefix(data, "/broadcast_users_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		executeBroadcast(chatID, messageID, id, "users")
		return
	}

	if strings.HasPrefix(data, "/broadcast_groups_") {
		idStr := strings.TrimPrefix(data, "/broadcast_groups_")
		id, err := strconv.Atoi(idStr)
		if err != nil {
			return
		}

		executeBroadcast(chatID, messageID, id, "groups")
		return
	}
}

// showBroadcastPreview shows a preview of the post with audience selection
func showBroadcastPreview(chatID int64, messageID int, postID int) {
	post, err := services.GetBlogPost(postID)
	if err != nil {
		return
	}

	userIDs, _ := services.GetAllDistinctUserIDs()
	groupIDs, _ := services.GetAllDistinctChatIDs()

	var text strings.Builder
	text.WriteString("📢 <b>Broadcast Preview</b>\n\n")
	text.WriteString("━━━━━━━━━━━━━━━━━━━━\n\n")
	text.WriteString(post.Content)
	text.WriteString("\n\n━━━━━━━━━━━━━━━━━━━━\n\n")
	text.WriteString(fmt.Sprintf("👤 Individual users: %d\n", len(userIDs)))
	text.WriteString(fmt.Sprintf("👥 Groups: %d\n\n", len(groupIDs)))
	text.WriteString("Choose audience:")

	keyboard := &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "🧪 Test (send to me)", CallbackData: fmt.Sprintf("/broadcast_test_%d", postID)},
			},
			{
				{Text: fmt.Sprintf("👤 Users (%d)", len(userIDs)), CallbackData: fmt.Sprintf("/broadcast_users_%d", postID)},
				{Text: fmt.Sprintf("👥 Groups (%d)", len(groupIDs)), CallbackData: fmt.Sprintf("/broadcast_groups_%d", postID)},
			},
			{
				{Text: "⬅️ Back to Post List", CallbackData: "/owner_broadcast"},
			},
		},
	}

	editMessage(chatID, messageID, text.String(), keyboard)
}

// executeBroadcast sends the blog post to the selected audience
func executeBroadcast(chatID int64, messageID int, postID int, audience string) {
	post, err := services.GetBlogPost(postID)
	if err != nil {
		return
	}

	adminUserID := config.GetAdminUserID()

	switch audience {
	case "test":
		msgPayload := payload.TgPlSendMessage{
			ChatId:                adminUserID,
			ParseMode:             payload.ParseModeHTML,
			Text:                  post.Content,
			DisableWebPagePreview: true,
		}

		message.NewSendMessage(msgPayload)

		editMessage(chatID, messageID, "✅ <b>Test broadcast sent to you.</b>\n\nCheck the message above.", createBackToBroadcastKeyboard(postID))

	case "users":
		userIDs, err := services.GetAllDistinctUserIDs()
		if err != nil {
			log.Printf("❌ Failed to get user IDs: %v", err)
			return
		}

		editMessage(chatID, messageID, fmt.Sprintf("📢 Broadcasting to %d users...", len(userIDs)), nil)

		sent := 0
		failed := 0

		for _, userID := range userIDs {
			msgPayload := payload.TgPlSendMessage{
				ChatId:                userID,
				ParseMode:             payload.ParseModeHTML,
				Text:                  post.Content,
				DisableNotification:   true,
				DisableWebPagePreview: true,
			}

			message.NewSendMessage(msgPayload)
			sent++
			time.Sleep(50 * time.Millisecond)
		}

		resultText := fmt.Sprintf("✅ <b>Broadcast to users complete!</b>\n\nSent: %d\nFailed: %d\nTotal: %d", sent, failed, len(userIDs))

		editMessage(chatID, messageID, resultText, createBackToBroadcastKeyboard(postID))
		log.Printf("📢 Broadcast to users complete: %d sent, %d failed", sent, failed)

	case "groups":
		groupIDs, err := services.GetAllDistinctChatIDs()
		if err != nil {
			log.Printf("❌ Failed to get group IDs: %v", err)
			return
		}

		editMessage(chatID, messageID, fmt.Sprintf("📢 Broadcasting to %d groups...", len(groupIDs)), nil)

		sent := 0
		failed := 0

		for _, groupID := range groupIDs {
			msgPayload := payload.TgPlSendMessage{
				ChatId:                groupID,
				ParseMode:             payload.ParseModeHTML,
				Text:                  post.Content,
				DisableNotification:   true,
				DisableWebPagePreview: true,
			}

			message.NewSendMessage(msgPayload)
			sent++
			time.Sleep(50 * time.Millisecond)
		}

		resultText := fmt.Sprintf("✅ <b>Broadcast to groups complete!</b>\n\nSent: %d\nFailed: %d\nTotal: %d", sent, failed, len(groupIDs))

		editMessage(chatID, messageID, resultText, createBackToBroadcastKeyboard(postID))
		log.Printf("📢 Broadcast to groups complete: %d sent, %d failed", sent, failed)
	}
}

// Owner texts of /reply.
const (
	replyUsageText     = "Usage: <code>/reply [report_id] your answer</code>"
	replyInvalidIDText = "Invalid report ID."
	replyNotFoundText  = "Report #%d not found."
	replySentText      = "✅ Reply sent to user %d (report #%d resolved)."
	replyInGroupText   = "✅ User %d never started the bot, so the reply went to the report's group with a mention (report #%d resolved)."
	replyFailedText    = "❌ Reply to user %d was not sent, report #%d stays open.\n\nReason: %s"
	replyUnknownText   = "⚠️ Reply to user %d may have been delivered, report #%d stays open. Check before sending it again.\n\n%s"
)

// replyMinArgs are "/reply", the report id and at least one word of text.
const replyMinArgs = 3

// handleReplyCommand handles /reply command - owner replies to a report. The
// reply is recorded in report_replies (source 'telegram'); the report is
// resolved only when the reply reached the user.
func handleReplyCommand(origMessage *response.TgMessage, origChat *response.TgChat, origUser *response.TgUser) {
	if isOwner(origUser.Id) == true {
		ownerText := replyCommandOutcome(origMessage.Text)
		msg := payload.TgPlSendMessage{
			ChatId:    origChat.Id,
			ParseMode: payload.ParseModeHTML,
			Text:      ownerText,
		}

		message.NewSendMessage(msg)
	}
}

// replyCommandOutcome runs "/reply <report_id> <text>" and returns the text
// for the owner.
func replyCommandOutcome(commandText string) string {
	result := replyUsageText
	args := strings.Fields(commandText)

	if len(args) >= replyMinArgs {
		result = replyToReportByArgs(commandText, args)
	}

	return result
}

// replyToReportByArgs parses the report id and replies to that report.
func replyToReportByArgs(commandText string, args []string) string {
	result := replyInvalidIDText
	reportID, err := strconv.Atoi(args[1])

	if err == nil {
		withoutCommand := textAfterField(commandText, args[0])
		replyText := textAfterField(withoutCommand, args[1])
		result = replyToReport(reportID, replyText)
	}

	return result
}

// textAfterField returns text without its leading field and the spaces around
// it; the line breaks inside the rest are kept.
func textAfterField(text, field string) string {
	trimmed := strings.TrimSpace(text)
	rest := strings.TrimPrefix(trimmed, field)
	result := strings.TrimSpace(rest)

	return result
}

// replyToReport sends the owner's reply to the reporter.
func replyToReport(reportID int, replyText string) string {
	result := fmt.Sprintf(replyNotFoundText, reportID)
	report, err := getReport(reportID)

	if err == nil {
		result = deliverOwnerReply(report, replyText)
	}

	return result
}

// deliverOwnerReply records the reply as 'sending', sends it, records the
// outcome and resolves the report when it was sent.
func deliverOwnerReply(report *services.Report, replyText string) string {
	reply, recordErr := createReportReply(report.ID, replyText, services.ReportReplySourceTelegram, services.ReportReplyStatusSending)

	if recordErr != nil {
		log.Printf("❌ Failed to record the reply to report #%d: %v", report.ID, recordErr)
	}

	target := reportTargetOf(report)
	delivery, sendErr := sendReplyToReporter(target, replyText)
	isRecorded := (recordErr == nil)
	sentText := replySentText

	if delivery.IsInGroup == true {
		sentText = replyInGroupText
	}

	result := fmt.Sprintf(sentText, report.UserID, report.ID)

	if (sendErr == nil) && (isRecorded == true) {
		recordReplySent(reply.ID, delivery)
	}

	if sendErr == nil {
		resolveOwnerReport(report.ID)
		log.Printf("💬 Owner replied to report #%d (user %d)", report.ID, report.UserID)
	}

	if (sendErr != nil) && (isRecorded == true) {
		recordOwnerReplyUndelivered(reply.ID, sendErr)
	}

	if sendErr != nil {
		reason := sendErr.Error()
		escapedReason := html.EscapeString(reason)
		failedText := ownerReplyFailedText(sendErr)
		result = fmt.Sprintf(failedText, report.UserID, report.ID, escapedReason)
		log.Printf("❌ Owner reply to report #%d (user %d) failed: %v", report.ID, report.UserID, sendErr)
	}

	return result
}

// recordOwnerReplyUndelivered stores a /reply send that did not get through:
// delivery unknown without an answer, failed otherwise (the owner sees the
// reason and can send it again, so a passing refusal is not retried).
func recordOwnerReplyUndelivered(replyID int, sendErr error) {
	reason := sendErr.Error()
	isUnknown := isReplyDeliveryUnknown(sendErr)

	if isUnknown == true {
		recordReplyUnknown(replyID, reason)
	}

	if isUnknown == false {
		recordReplyFailed(replyID, reason)
	}
}

// ownerReplyFailedText picks the owner's answer for a failed send: a send
// without an answer from Telegram may have reached the user.
func ownerReplyFailedText(sendErr error) string {
	result := replyFailedText

	if isReplyDeliveryUnknown(sendErr) == true {
		result = replyUnknownText
	}

	return result
}

// resolveOwnerReport resolves a report after a delivered reply.
func resolveOwnerReport(reportID int) {
	err := resolveReport(reportID)

	if err != nil {
		log.Printf("❌ Failed to resolve report #%d: %v", reportID, err)
	}
}

// handleReportsCallback shows open reports in owner panel
func handleReportsCallback(chatID int64, messageID int) {
	reports, err := services.GetOpenReports()
	if err != nil {
		log.Printf("❌ Failed to get reports: %v", err)
		return
	}

	var text strings.Builder
	text.WriteString("🐞 <b>Open Reports</b>\n\n")

	if len(reports) == 0 {
		text.WriteString("<i>No open reports.</i>\n")
	}

	for _, r := range reports {
		text.WriteString(fmt.Sprintf("<b>#%d</b> ", r.ID))
		text.WriteString(fmt.Sprintf("from %s", html.EscapeString(r.FirstName)))

		if r.Username != "" {
			text.WriteString(fmt.Sprintf(" (@%s)", r.Username))
		}

		text.WriteString(fmt.Sprintf("\n📅 %s\n", r.CreatedAt.Format("2006-01-02 15:04")))

		msg := r.Message
		if len(msg) > 100 {
			msg = msg[:100] + "..."
		}

		text.WriteString(fmt.Sprintf("📝 %s\n", html.EscapeString(msg)))
		text.WriteString(fmt.Sprintf("💬 <code>/reply %d your answer</code>\n\n", r.ID))
	}

	keyboard := &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "⬅️ Back to Owner", CallbackData: "/owner"},
			},
		},
	}

	editMessage(chatID, messageID, text.String(), keyboard)
}

// createBackToBroadcastKeyboard creates a back button keyboard
func createBackToBroadcastKeyboard(postID int) *api.TgInlineKeyboardMarkup {
	return &api.TgInlineKeyboardMarkup{
		InlineKeyboard: [][]api.TgInlineKeyboardButton{
			{
				{Text: "⬅️ Back to Preview", CallbackData: fmt.Sprintf("/broadcast_preview_%d", postID)},
			},
			{
				{Text: "⬅️ Back to Owner", CallbackData: "/owner"},
			},
		},
	}
}
