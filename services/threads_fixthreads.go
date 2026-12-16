package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// fixthreads (github.com/seriaati/fixthreads) reads Threads posts with a
// logged-in session; the bot asks it only for posts hidden from logged-out viewers.

const (
	// threadsFixthreadsBase is the public fixthreads instance.
	threadsFixthreadsBase = "https://fixthreads.seria.moe"

	// fixthreadsServiceName is the outage-tracker key of fixthreads.
	fixthreadsServiceName = "fixthreads"

	// fixthreadsMediaScheme is the only scheme a media redirect may use.
	fixthreadsMediaScheme = "https"

	// fixthreadsNoText is the caption fixthreads shows for a post without text.
	fixthreadsNoText = "-# (no text)"

	// fixthreadsReplyPrefix starts the "Replying to" line above the caption.
	fixthreadsReplyPrefix = "-# ↩️"

	// fixthreadsQuoteMark starts each line of the parent's text in the
	// "Replying to" header text.
	fixthreadsQuoteMark = ">"

	// fixthreadsQuotePrefix starts the block of a quoted post.
	fixthreadsQuotePrefix = "-# ↪️"

	// Component types of the Discord component embed.
	fixthreadsTypeSection = 9
	fixthreadsTypeText    = 10
	fixthreadsTypeGallery = 12

	// fixthreadsVideoExt marks a video slot (".jpg" is a photo).
	fixthreadsVideoExt = "mp4"

	// fixthreadsEllipsis ends a caption fixthreads cut to fit Discord's limit.
	fixthreadsEllipsis = "…"

	// threadsSharePathPrefix starts an app share link's path, which has no post code.
	threadsSharePathPrefix = "share/"

	// Content-type prefixes the probe accepts as media.
	mimeImagePrefix = "image/"
	mimeVideoPrefix = "video/"
)

var (
	// fixthreadsEmbedPattern captures the component-embed JSON of the page.
	fixthreadsEmbedPattern = regexp.MustCompile(`(?s)<script id="discord:component-embed" type="application/json">(.*?)</script>`)

	// fixthreadsAuthorPattern captures the author from the header text.
	fixthreadsAuthorPattern = regexp.MustCompile(`^### \[@([A-Za-z0-9._]+)\]`)

	// fixthreadsReplyAuthorPattern captures the parent's username in the
	// "Replying to" line.
	fixthreadsReplyAuthorPattern = regexp.MustCompile(`\[@([A-Za-z0-9._]+)\]`)

	// fixthreadsOwnSlotPattern matches the post's own media slots ("0.jpg",
	// "3.mp4"); a quoted post's slots start with "q", the avatar is "a".
	fixthreadsOwnSlotPattern = regexp.MustCompile(`/m/[A-Za-z0-9_-]+/\d+\.(jpg|mp4)$`)

	// fixthreadsPostLinkPattern captures the post code of the "Open on
	// Threads" button.
	fixthreadsPostLinkPattern = regexp.MustCompile(`threads\.com/@[A-Za-z0-9._]+/post/([A-Za-z0-9_-]+)`)

	// fixthreadsLinkPattern turns a linked @mention or #hashtag back into its
	// plain text.
	fixthreadsLinkPattern = regexp.MustCompile(`\[([@#][^\]]+)\]\(https://www\.threads\.com/[^)]*\)`)

	// fixthreadsEscapePattern removes the Markdown escapes fixthreads adds.
	fixthreadsEscapePattern = regexp.MustCompile(`\\([\\*_~` + "`" + `|>#\[\]-])`)

	// fixthreadsCutLinkPattern captures the text of a mention or hashtag link
	// that fixthreads' cut left unclosed at the end of the caption.
	fixthreadsCutLinkPattern = regexp.MustCompile(`\[([@#][^\]\s]*)(?:\]\([^)\s]*)?…$`)

	// fixthreadsCutEscapePattern matches an escape backslash the cut left last.
	fixthreadsCutEscapePattern = regexp.MustCompile(`\\…$`)

	// threadsPostPhotoPattern matches a post photo on the CDN (t51.*-15); a
	// link card's preview image has another path.
	threadsPostPhotoPattern = regexp.MustCompile(`/t51\.\d+-15/`)

	// fixthreadsMediaDomains are the hosts a media slot may redirect to.
	fixthreadsMediaDomains = []string{"cdninstagram.com", "fbcdn.net"}
)

var (
	// errFixthreadsNoEmbed marks a page without the component embed.
	errFixthreadsNoEmbed = errors.New("no component embed on the fixthreads page")

	// errFixthreadsOtherPost marks an embed of another post than the one asked.
	errFixthreadsOtherPost = errors.New("the fixthreads embed is about another post")

	// errFixthreadsOffCDN marks a media slot that redirects off the Meta CDN.
	errFixthreadsOffCDN = errors.New("fixthreads media is not on the Instagram CDN")

	// errFixthreadsOffInstance marks a media slot link off the fixthreads host.
	errFixthreadsOffInstance = errors.New("fixthreads media slot is not on the fixthreads host")

	// errFixthreadsProbeNoMedia marks a probe post embed without a media slot.
	errFixthreadsProbeNoMedia = errors.New("no media slot in the fixthreads embed of the probe post")
)

// fixthreadsEmbed is the component-embed JSON of a post.
type fixthreadsEmbed struct {
	Component fixthreadsComponent `json:"component"`
}

// fixthreadsComponent is one component; only the fields the bot reads.
type fixthreadsComponent struct {
	Type       int                   `json:"type"`
	Content    string                `json:"content"`
	URL        string                `json:"url"`
	Components []fixthreadsComponent `json:"components"`
	Items      []fixthreadsItem      `json:"items"`
}

// fixthreadsItem is one gallery item.
type fixthreadsItem struct {
	Media struct {
		URL string `json:"url"`
	} `json:"media"`
}

// ExtractFixthreads reads a post hidden from logged-out viewers from
// fixthreads; one it can't read either stays ErrThreadsPostUnavailable.
func (e *ThreadsExtractor) ExtractFixthreads(ctx context.Context, postURL string) ([]*MediaInfo, error) {
	var result []*MediaInfo
	post, err := e.readFixthreadsPost(ctx, postURL)

	if err == nil {
		post.Media, err = e.resolveFixthreadsMedia(ctx, post.Media)
	}

	if err == nil {
		result, err = e.buildMedia(ctx, post, postURL)
	}

	return result, err
}

// readFixthreadsPost fetches and parses the fixthreads page of a post and
// reports the call to the outage tracker; media are still slot links.
func (e *ThreadsExtractor) readFixthreadsPost(ctx context.Context, postURL string) (threadsPost, error) {
	var post threadsPost
	var page string
	postPath := e.fixthreadsPostPath(ctx, postURL)
	call := threadsCall{parseCode: ServiceErrorWrongContent}
	err := fmt.Errorf("not a Threads post URL: %s", postURL)

	if postPath != "" {
		pageURL := fmt.Sprintf("%s/%s", e.fxBase, postPath)
		page, call.fetchErr = e.fetchFixthreadsPage(ctx, pageURL)
		err = call.fetchErr
	}

	// fixthreads' redirect back to threads.com is an answer about the post,
	// not an outage.
	isNotRead := errors.Is(call.fetchErr, ErrThreadsPostUnavailable)

	if isNotRead == true {
		call.parseErr = call.fetchErr
		call.fetchErr = nil
	}

	if err == nil {
		wantCode := threadsPostCode(postPath)
		post, call.parseErr = parseFixthreadsPage(page, wantCode)
		err = call.parseErr
	}

	if postPath != "" {
		call.ctxErr = ctx.Err()
		reportThreadsCall(fixthreadsServiceName, call, err)
	}

	return post, err
}

// fixthreadsPostPath returns the "@user/post/<code>" path, or a short link
// threads.com can't resolve as it is (fixthreads serves those too).
func (e *ThreadsExtractor) fixthreadsPostPath(ctx context.Context, postURL string) string {
	result, err := e.resolvePostPath(ctx, postURL)
	shortPath := threadsPostPath(postURL)
	isShort := isThreadsShortPath(shortPath)

	if (err != nil) && (isShort == true) {
		result = shortPath
	}

	if (err != nil) && (isShort == false) {
		result = ""
	}

	return result
}

// threadsPostCode returns the post code of "@user/post/<code>" or
// "t/<code>", "" for a "share/<id>" path.
func threadsPostCode(postPath string) string {
	result := ""
	isShare := strings.HasPrefix(postPath, threadsSharePathPrefix)
	slash := strings.LastIndex(postPath, "/")

	if (isShare == false) && (slash >= 0) {
		result = postPath[(slash + 1):]
	}

	return result
}

// fetchFixthreadsPage downloads the page without following redirects:
// fixthreads redirects to threads.com when it can't read the post either.
func (e *ThreadsExtractor) fetchFixthreadsPage(ctx context.Context, pageURL string) (string, error) {
	result := ""
	var body []byte
	var resp *http.Response
	requestCtx, cancel := context.WithTimeout(ctx, threadsFetchTimeout)

	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, pageURL, nil)
	client := noRedirectClient()

	if err == nil {
		req.Header.Set("User-Agent", threadsVxUserAgent)
		resp, err = client.Do(req)
	}

	if err == nil {
		defer resp.Body.Close()

		limited := io.LimitReader(resp.Body, threadsMaxPage)
		body, err = io.ReadAll(limited)
	}

	isRedirect := (err == nil) && (resp.StatusCode >= http.StatusMultipleChoices) && (resp.StatusCode < http.StatusBadRequest)
	isOtherStatus := (err == nil) && (isRedirect == false) && (resp.StatusCode != http.StatusOK)

	if isRedirect == true {
		err = fmt.Errorf("%w: fixthreads could not read it either", ErrThreadsPostUnavailable)
	}

	if isOtherStatus == true {
		err = &httpStatusError{URL: pageURL, StatusCode: resp.StatusCode}
	}

	if err == nil {
		result = string(body)
	}

	return result, err
}

// noRedirectClient is the shared HTTP client that returns a redirect instead
// of following it.
func noRedirectClient() *http.Client {
	result := &http.Client{Transport: SharedHTTPClient.Transport, CheckRedirect: stopAtFirstRedirect}

	return result
}

// parseFixthreadsPage reads author, caption and the post's own media slots
// from the component embed; wantCode ("" to skip) must be the embed's post.
func parseFixthreadsPage(page, wantCode string) (threadsPost, error) {
	result := threadsPost{}
	var embed fixthreadsEmbed
	err := errFixthreadsNoEmbed
	match := fixthreadsEmbedPattern.FindStringSubmatch(page)

	if len(match) == 2 {
		err = json.Unmarshal([]byte(match[1]), &embed)
	}

	if err == nil {
		components := embed.Component.Components
		result, err = parseFixthreadsComponents(components, wantCode)
	}

	return result, err
}

// parseFixthreadsComponents reads the post from the embed's components.
func parseFixthreadsComponents(components []fixthreadsComponent, wantCode string) (threadsPost, error) {
	result := threadsPost{}
	var err error
	header := fixthreadsHeaderTexts(components)
	postCode := fixthreadsPostCode(components)
	isOtherPost := (wantCode != "") && (postCode != wantCode)

	if len(header) > 0 {
		authorMatch := fixthreadsAuthorPattern.FindStringSubmatch(header[0])

		if len(authorMatch) == 2 {
			result.Author = authorMatch[1]
		}
	}

	result.Text = fixthreadsCaption(header)
	result.Media = fixthreadsSlots(components)
	result.Parent = fixthreadsParent(header)

	if result.Author == "" {
		err = fmt.Errorf("%w: no author", errFixthreadsNoEmbed)
	}

	if (err == nil) && (isOtherPost == true) {
		err = fmt.Errorf("%w: %q instead of %q", errFixthreadsOtherPost, postCode, wantCode)
	}

	isEmpty := (err == nil) && (result.Text == "") && (len(result.Media) == 0)

	if isEmpty == true {
		err = fixthreadsEmptyPostError(components)
	}

	return result, err
}

// fixthreadsHeaderTexts returns the texts above the media: inside the
// avatar section, or the leading text components of a post without avatar.
func fixthreadsHeaderTexts(components []fixthreadsComponent) []string {
	var result []string
	source := components
	hasSection := (len(components) > 0) && (components[0].Type == fixthreadsTypeSection)

	if hasSection == true {
		source = components[0].Components
	}

	for _, component := range source {
		if component.Type != fixthreadsTypeText {
			break
		}

		result = append(result, component.Content)
	}

	return result
}

// fixthreadsCaption returns the post text: the last header text, which is
// neither the author line nor the "Replying to" line, made plain.
func fixthreadsCaption(header []string) string {
	result := ""
	last := ""

	if len(header) > 1 {
		last = header[len(header)-1]
	}

	isReplyLine := strings.HasPrefix(last, fixthreadsReplyPrefix)
	isCaption := (last != "") && (last != fixthreadsNoText) && (isReplyLine == false)

	if isCaption == true {
		result = fixthreadsPlainText(last)
	}

	return result
}

// fixthreadsPlainText undoes the Markdown fixthreads adds for Discord.
func fixthreadsPlainText(markdown string) string {
	withoutLinks := fixthreadsLinkPattern.ReplaceAllString(markdown, "$1")
	withoutCutLink := fixthreadsCutLinkPattern.ReplaceAllString(withoutLinks, "$1"+fixthreadsEllipsis)
	withoutCutEscape := fixthreadsCutEscapePattern.ReplaceAllString(withoutCutLink, fixthreadsEllipsis)
	unescaped := fixthreadsEscapePattern.ReplaceAllString(withoutCutEscape, "$1")
	result := strings.TrimSpace(unescaped)

	return result
}

// fixthreadsSlots lists the post's own media slots in order (a quoted
// post's gallery is skipped); the type comes from the slot's extension.
func fixthreadsSlots(components []fixthreadsComponent) []threadsMedia {
	var result []threadsMedia

	for _, component := range components {
		if component.Type == fixthreadsTypeGallery {
			slots := fixthreadsOwnSlots(component.Items)
			result = append(result, slots...)
		}
	}

	return result
}

// fixthreadsOwnSlots returns the own slots of one gallery.
func fixthreadsOwnSlots(items []fixthreadsItem) []threadsMedia {
	var result []threadsMedia

	for _, item := range items {
		match := fixthreadsOwnSlotPattern.FindStringSubmatch(item.Media.URL)
		isSlot := (len(match) == 2)
		mediaType := MediaTypePhoto

		if (isSlot == true) && (match[1] == fixthreadsVideoExt) {
			mediaType = MediaTypeVideo
		}

		if isSlot == true {
			result = append(result, threadsMedia{Type: mediaType, URL: item.Media.URL})
		}
	}

	return result
}

// fixthreadsParent reads the replied-to post from the "Replying to" header
// text (fixthreads shows no parent media).
func fixthreadsParent(header []string) *threadsPost {
	var result *threadsPost

	for _, text := range header {
		isReplyLine := strings.HasPrefix(text, fixthreadsReplyPrefix)

		if (isReplyLine == true) && (result == nil) {
			result = parseFixthreadsReplyLine(text)
		}
	}

	return result
}

// parseFixthreadsReplyLine turns one "Replying to" header text into the
// parent post, or nil without a username.
func parseFixthreadsReplyLine(text string) *threadsPost {
	var result *threadsPost
	lines := strings.Split(text, "\n")
	authorMatch := fixthreadsReplyAuthorPattern.FindStringSubmatch(lines[0])
	quoted := make([]string, 0, len(lines))

	for _, line := range lines[1:] {
		isQuote := strings.HasPrefix(line, fixthreadsQuoteMark)
		withoutMark := strings.TrimPrefix(line, fixthreadsQuoteMark)
		unquoted := strings.TrimPrefix(withoutMark, " ")

		if isQuote == true {
			quoted = append(quoted, unquoted)
		}
	}

	if len(authorMatch) == 2 {
		joined := strings.Join(quoted, "\n")
		text := fixthreadsPlainText(joined)
		result = &threadsPost{Author: authorMatch[1], Text: text}
	}

	return result
}

// fixthreadsPostCode returns the post code of the "Open on Threads" button.
func fixthreadsPostCode(components []fixthreadsComponent) string {
	result := ""

	for _, component := range components {
		for _, child := range component.Components {
			match := fixthreadsPostLinkPattern.FindStringSubmatch(child.URL)

			if (result == "") && (len(match) == 2) {
				result = match[1]
			}
		}
	}

	return result
}

// fixthreadsEmptyPostError tells a post that only quotes another post from
// an embed whose format changed.
func fixthreadsEmptyPostError(components []fixthreadsComponent) error {
	result := errThreadsPostEmpty

	for _, component := range components {
		isQuote := strings.HasPrefix(component.Content, fixthreadsQuotePrefix)
		isQuoteSection := (len(component.Components) > 0) && (strings.HasPrefix(component.Components[0].Content, fixthreadsQuotePrefix) == true)

		if (isQuote == true) || (isQuoteSection == true) {
			result = errThreadsPostQuoteOnly
		}
	}

	return result
}

// resolveFixthreadsMedia turns each slot link into its CDN URL, dropping a
// link card's preview image; no slot resolving at all is an error.
func (e *ThreadsExtractor) resolveFixthreadsMedia(ctx context.Context, slots []threadsMedia) ([]threadsMedia, error) {
	var result []threadsMedia
	var err error
	var lastErr error
	resolved := 0

	for _, slot := range slots {
		mediaURL, slotErr := e.resolveFixthreadsSlot(ctx, slot.URL)
		isPostMedia := (slotErr == nil) && (isFixthreadsLinkCard(slot.Type, mediaURL) == false)

		if slotErr != nil {
			lastErr = slotErr
		}

		if slotErr == nil {
			resolved++
		}

		if isPostMedia == true {
			result = append(result, threadsMedia{Type: slot.Type, URL: mediaURL})
		}
	}

	if (len(slots) > 0) && (resolved == 0) {
		err = fmt.Errorf("no fixthreads media slot resolved: %w", lastErr)
	}

	return result, err
}

// isFixthreadsLinkCard reports a photo that is not a post photo: fixthreads
// shows a link card's preview image when a post has no media of its own.
func isFixthreadsLinkCard(mediaType, mediaURL string) bool {
	isPostPhoto := threadsPostPhotoPattern.MatchString(mediaURL)
	result := (mediaType == MediaTypePhoto) && (isPostPhoto == false)

	return result
}

// resolveFixthreadsSlot reads the redirect of a media slot and accepts only
// an https URL on the Meta CDN.
func (e *ThreadsExtractor) resolveFixthreadsSlot(ctx context.Context, slotURL string) (string, error) {
	result := ""
	var resp *http.Response
	requestCtx, cancel := context.WithTimeout(ctx, threadsFetchTimeout)

	defer cancel()

	err := e.checkFixthreadsSlotURL(slotURL)
	var req *http.Request
	client := noRedirectClient()

	if err == nil {
		req, err = http.NewRequestWithContext(requestCtx, http.MethodGet, slotURL, nil)
	}

	if err == nil {
		req.Header.Set("User-Agent", threadsVxUserAgent)
		resp, err = client.Do(req)
	}

	if err == nil {
		defer resp.Body.Close()

		result = resp.Header.Get("Location")
	}

	if (err == nil) && (result == "") {
		err = fmt.Errorf("fixthreads media slot gave no redirect (HTTP %d): %s", resp.StatusCode, slotURL)
	}

	if err == nil {
		err = e.checkFixthreadsMediaURL(result)
	}

	return result, err
}

// checkFixthreadsSlotURL accepts a slot link only on the fixthreads host
// itself, so a changed page can't make the bot request another host.
func (e *ThreadsExtractor) checkFixthreadsSlotURL(slotURL string) error {
	var result error
	host, scheme := urlHostAndScheme(slotURL)
	baseHost, baseScheme := urlHostAndScheme(e.fxBase)
	isInstance := (host != "") && (host == baseHost) && (scheme == baseScheme)

	if isInstance == false {
		result = fmt.Errorf("%w: %s", errFixthreadsOffInstance, slotURL)
	}

	return result
}

// checkFixthreadsMediaURL accepts only an https URL on the Meta CDN.
func (e *ThreadsExtractor) checkFixthreadsMediaURL(mediaURL string) error {
	var result error
	host, scheme := urlHostAndScheme(mediaURL)
	isAllowedHost := false

	for _, domain := range e.fxMediaDomains {
		isAllowedHost = (isAllowedHost == true) || (hostMatchesDomain(host, domain) == true)
	}

	isMediaURL := (host != "") && (scheme == e.fxMediaScheme) && (isAllowedHost == true)

	if isMediaURL == false {
		result = fmt.Errorf("%w: %s", errFixthreadsOffCDN, mediaURL)
	}

	return result
}

// checkFixthreadsHealth reads a hidden post like a user's link (page, post,
// a media slot on the CDN) and checks that its first item downloads as media.
func (e *ThreadsExtractor) checkFixthreadsHealth(ctx context.Context, postPath string) error {
	post, err := e.readFixthreadsPostPath(ctx, postPath)

	if (err == nil) && (len(post.Media) == 0) {
		err = errFixthreadsProbeNoMedia
	}

	if err == nil {
		post.Media, err = e.resolveFixthreadsMedia(ctx, post.Media[:1])
	}

	// The first slot may resolve to a link card's image, which is dropped.
	if (err == nil) && (len(post.Media) == 0) {
		err = errFixthreadsProbeNoMedia
	}

	if err == nil {
		err = checkFixthreadsMediaDownload(ctx, post.Media[0].URL)
	}

	return err
}

// readFixthreadsPostPath reads the post of "@user/post/<code>" from its
// fixthreads page.
func (e *ThreadsExtractor) readFixthreadsPostPath(ctx context.Context, postPath string) (threadsPost, error) {
	var result threadsPost
	pageURL := fmt.Sprintf("%s/%s", e.fxBase, postPath)
	page, err := e.fetchFixthreadsPage(ctx, pageURL)

	if err == nil {
		wantCode := threadsPostCode(postPath)
		result, err = parseFixthreadsPage(page, wantCode)
	}

	return result, err
}

// checkFixthreadsMediaDownload requests a media URL and accepts HTTP 200 with
// an image or video content type; the body is not read.
func checkFixthreadsMediaDownload(ctx context.Context, mediaURL string) error {
	var resp *http.Response
	requestCtx, cancel := context.WithTimeout(ctx, threadsFetchTimeout)

	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodGet, mediaURL, nil)

	if err == nil {
		resp, err = SharedHTTPClient.Do(req)
	}

	if err == nil {
		defer resp.Body.Close()

		contentType := resp.Header.Get("Content-Type")
		mimeType := extractMimeType(contentType)
		isImage := strings.HasPrefix(mimeType, mimeImagePrefix)
		isVideo := strings.HasPrefix(mimeType, mimeVideoPrefix)
		isMedia := (isImage == true) || (isVideo == true)
		isMediaAnswer := (resp.StatusCode == http.StatusOK) && (isMedia == true)

		if isMediaAnswer == false {
			err = fmt.Errorf("probe media answered HTTP %d %q", resp.StatusCode, mimeType)
		}
	}

	return err
}
