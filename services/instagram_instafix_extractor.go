package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/timoffmax/social-link-bot/config"
)

// InstagramInstaFixExtractor reads every slide of an Instagram post from an
// InstaFix mirror: /images/{shortcode}/{n} 302-redirects to slide n on the
// Instagram CDN and answers 200 with an empty body past the last slide.
type InstagramInstaFixExtractor struct {
	tempDir string
}

// instaFixServiceName is the outage-tracker key for the InstaFix mirror.
const instaFixServiceName = "instafix"

const (
	// instaFixMaxSlides is Instagram's carousel maximum; InstaFix has no cap.
	instaFixMaxSlides = 20

	// instaFixMaxAnswerBody caps the slide answer read (a redirect page or an
	// error text).
	instaFixMaxAnswerBody = int64(64 * 1024)

	// instaFixNotFoundText is InstaFix's error body for a deleted, private or
	// gated post.
	instaFixNotFoundText = "post not found"
)

// instaFixBudget caps the whole carousel, so kkinstagram and the OG preview
// keep time in the chain's 90 s when the mirror or the CDN is slow.
var instaFixBudget = 45 * time.Second

// instaFixCDNDomains are the hosts a slide redirect may point to.
var instaFixCDNDomains = []string{"cdninstagram.com", "fbcdn.net"}

// errInstaFixPostNotFound marks a post InstaFix could not read (deleted,
// private or gated): not the mirror's fault, so not an outage.
var errInstaFixPostNotFound = errors.New("instafix: post not found")

// errInstaFixSlideDownload marks a failed CDN download of a slide the mirror
// named correctly (too big, a CDN error): skipped, and not an outage.
var errInstaFixSlideDownload = errors.New("instafix: slide download failed")

// instaFixSlideAnswer is what the mirror said about one slide: the CDN URL,
// or the end of the carousel.
type instaFixSlideAnswer struct {
	MediaURL string
	IsEnd    bool
}

// NewInstagramInstaFixExtractor creates a new InstaFix carousel extractor.
func NewInstagramInstaFixExtractor(tempDir string) *InstagramInstaFixExtractor {
	return &InstagramInstaFixExtractor{
		tempDir: tempDir,
	}
}

// mirrorHost reads the InstaFix host on every call, so an owner change applies
// without a restart.
func (e *InstagramInstaFixExtractor) mirrorHost() string {
	result := config.GetInstaFixHost()

	return result
}

// ExtractMedia downloads every slide of an Instagram post in order, within
// instaFixBudget. A slide whose download fails is skipped; a mirror failure
// keeps the slides before it, and fails only when there are none.
func (e *InstagramInstaFixExtractor) ExtractMedia(ctx context.Context, instagramURL string) ([]*MediaInfo, error) {
	var result []*MediaInfo
	var err error
	_, shortcode := instagramPostPath(instagramURL)
	budgetCtx, cancel := context.WithTimeout(ctx, instaFixBudget)

	defer cancel()

	if shortcode == "" {
		err = fmt.Errorf("cannot extract post ID from URL: %s", instagramURL)
	}

	if err == nil {
		result, err = e.fetchSlides(budgetCtx, shortcode)
	}

	if err == nil {
		e.describeSlides(result, instagramURL)
		appendOriginalURL(result, instagramURL)
	}

	return result, err
}

// fetchSlides requests slides 1..instaFixMaxSlides until the carousel ends,
// the mirror fails or the budget runs out; a slide whose download fails is
// skipped.
func (e *InstagramInstaFixExtractor) fetchSlides(ctx context.Context, shortcode string) ([]*MediaInfo, error) {
	var result []*MediaInfo
	var err error
	timestamp := time.Now().UnixNano()

	for index := 1; index <= instaFixMaxSlides; index++ {
		slide, isEnd, slideErr := e.fetchSlide(ctx, shortcode, index, timestamp)
		isSkipped := errors.Is(slideErr, errInstaFixSlideDownload) && (ctx.Err() == nil)
		isMirrorAnswer := (slideErr == nil) || (isSkipped == true)

		if (index == 1) && (isMirrorAnswer == true) && (isEnd == false) {
			ReportServiceSuccess(instaFixServiceName)
		}

		if isSkipped == true {
			log.Printf("⚠️ [instafix] skipping %v", slideErr)
			err = slideErr
			continue
		}

		if slideErr != nil {
			err = slideErr
			break
		}

		if isEnd == true {
			break
		}

		result = append(result, slide)
	}

	result, err = e.settleSlides(result, err, shortcode)

	return result, err
}

// settleSlides keeps the slides fetched despite a failure; with none, the
// error stands (and feeds the tracker when it is the mirror's fault).
func (e *InstagramInstaFixExtractor) settleSlides(slides []*MediaInfo, err error, shortcode string) ([]*MediaInfo, error) {
	result := slides
	resultErr := err
	hasSlides := (len(slides) > 0)

	if (hasSlides == true) && (err != nil) {
		log.Printf("⚠️ [instafix] keeping %d slide(s) of %s after: %v", len(slides), shortcode, err)
		resultErr = nil
	}

	if (hasSlides == false) && (err == nil) {
		resultErr = fmt.Errorf("instafix returned no slide for %s", shortcode)
	}

	isServiceFault := (hasSlides == false) && (isInstaFixServiceFault(resultErr) == true)

	if isServiceFault == true {
		ReportServiceFailure(instaFixServiceName, resultErr.Error())
	}

	if hasSlides == true {
		log.Printf("✅ [instafix] Downloaded %d slide(s) of %s", len(slides), shortcode)
	}

	return result, resultErr
}

// isInstaFixServiceFault reports whether a failure is the mirror's: a missing
// post, a bounce to instagram.com, a failed CDN download and the deadline are
// not.
func isInstaFixServiceFault(err error) bool {
	result := (err != nil)
	result = result && (errors.Is(err, errInstaFixPostNotFound) == false)
	result = result && (errors.Is(err, errInstaFixSlideDownload) == false)
	result = result && (errors.Is(err, errRedirectorOriginBounce) == false)
	result = result && (errors.Is(err, context.DeadlineExceeded) == false)
	result = result && (errors.Is(err, context.Canceled) == false)

	return result
}

// fetchSlide asks the mirror for one slide and downloads it; isEnd is true
// past the last slide.
func (e *InstagramInstaFixExtractor) fetchSlide(ctx context.Context, shortcode string, index int, timestamp int64) (*MediaInfo, bool, error) {
	var result *MediaInfo
	slideURL := fmt.Sprintf("https://%s/images/%s/%d", e.mirrorHost(), shortcode, index)
	answer, err := e.askSlide(ctx, slideURL)

	if (err == nil) && (answer.IsEnd == false) {
		name := fmt.Sprintf("instagram_instafix_%s_%d_%d", shortcode, timestamp, index)
		basePath := filepath.Join(e.tempDir, name)
		result, err = e.downloadSlide(ctx, answer.MediaURL, basePath)
	}

	if err != nil {
		err = fmt.Errorf("slide %d of %s: %w", index, shortcode, err)
	}

	return result, answer.IsEnd, err
}

// askSlide requests a slide without following the redirect and reads the
// answer: a 302 to the CDN, the empty 200 past the end, or a failure.
func (e *InstagramInstaFixExtractor) askSlide(ctx context.Context, slideURL string) (instaFixSlideAnswer, error) {
	result := instaFixSlideAnswer{}
	var resp *http.Response
	var body []byte
	client := &http.Client{Transport: SharedHTTPClient.Transport, Timeout: SharedHTTPClient.Timeout, CheckRedirect: stopAtFirstRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, slideURL, nil)

	if err == nil {
		req.Header.Set("User-Agent", redirectorBotUserAgent)
		resp, err = client.Do(req)
	}

	if err == nil {
		defer resp.Body.Close()

		limited := io.LimitReader(resp.Body, instaFixMaxAnswerBody)
		body, err = io.ReadAll(limited)
	}

	if err == nil {
		result, err = e.readSlideAnswer(resp, body)
	}

	return result, err
}

// readSlideAnswer maps the mirror's answer to a CDN URL, the end of the
// carousel or an error.
func (e *InstagramInstaFixExtractor) readSlideAnswer(resp *http.Response, body []byte) (instaFixSlideAnswer, error) {
	result := instaFixSlideAnswer{}
	var err error
	text := strings.TrimSpace(string(body))
	isRedirect := (resp.StatusCode >= 300) && (resp.StatusCode < 400)
	isEnd := (http.StatusOK == resp.StatusCode) && (len(body) == 0)
	isNotFound := (http.StatusInternalServerError == resp.StatusCode) && (strings.Contains(text, instaFixNotFoundText) == true)

	switch {
	case isRedirect == true:
		result.MediaURL, err = e.slideLocation(resp)
	case isEnd == true:
		result.IsEnd = true
	case isNotFound == true:
		err = errInstaFixPostNotFound
	default:
		err = fmt.Errorf("unexpected HTTP %d from %s", resp.StatusCode, e.mirrorHost())
	}

	return result, err
}

// slideLocation returns the redirect target when it is on the Instagram CDN.
func (e *InstagramInstaFixExtractor) slideLocation(resp *http.Response) (string, error) {
	result := ""
	location, err := resp.Location()

	if err == nil {
		result, err = checkInstaFixLocation(location)
	}

	if err != nil {
		err = fmt.Errorf("bad redirect from %s: %w", e.mirrorHost(), err)
	}

	return result, err
}

// checkInstaFixLocation accepts an https URL on the Instagram CDN and marks a
// redirect to instagram.com as an origin bounce.
func checkInstaFixLocation(location *url.URL) (string, error) {
	result := location.String()
	var err error
	host := strings.ToLower(location.Hostname())
	isCDN := (location.Scheme == "https") && (isInstaFixCDNHost(host) == true)
	isOrigin := hostMatchesDomain(host, "instagram.com")

	if isOrigin == true {
		err = fmt.Errorf("%w: %s", errRedirectorOriginBounce, host)
	}

	if (isOrigin == false) && (isCDN == false) {
		err = fmt.Errorf("redirect off the Instagram CDN: %s", host)
	}

	return result, err
}

// isInstaFixCDNHost reports whether a host is on the Instagram CDN.
func isInstaFixCDNHost(host string) bool {
	result := false

	for _, domain := range instaFixCDNDomains {
		result = result || hostMatchesDomain(host, domain)
	}

	return result
}

// downloadSlide downloads one CDN slide under ctx and checks it is real media;
// a failure is marked errInstaFixSlideDownload.
func (e *InstagramInstaFixExtractor) downloadSlide(ctx context.Context, mediaURL, basePath string) (*MediaInfo, error) {
	var result *MediaInfo
	request := mediaRequest{URL: mediaURL, LimitFor: instaFixLimitFor}
	download, err := downloadMediaCapped(ctx, request, basePath)

	if err == nil {
		err = validateRedirectorMedia(e.mirrorHost(), "instagram.com", download.FinalURL, download.ContentType, download.Size)
	}

	if err == nil {
		result = renameRedirectorMedia(download, basePath)
	}

	if err != nil {
		os.Remove(basePath)
		err = fmt.Errorf("%w: %w", errInstaFixSlideDownload, err)
	}

	return result, err
}

// instaFixLimitFor caps every slide at Telegram's upload limit (a photo above
// sendPhoto's limit is shrunk before sending, see PreparePhotos).
func instaFixLimitFor(mimeType string) int64 {
	result := TelegramUploadLimitBytes

	return result
}

// renameRedirectorMedia gives a downloaded file the extension of its type and
// returns it as a MediaInfo.
func renameRedirectorMedia(download mediaDownload, basePath string) *MediaInfo {
	mediaType, ext := classifyRedirectorMedia(download.ContentType, download.FinalURL)
	filePath := basePath + ext
	err := os.Rename(basePath, filePath)

	if err != nil {
		filePath = basePath
	}

	result := &MediaInfo{Type: mediaType, Filename: filePath}

	return result
}

// describeSlides sets the post link and gate blur on every slide and the
// author caption on the first (the album's caption); the others get only the
// original link from appendOriginalURL.
func (e *InstagramInstaFixExtractor) describeSlides(slides []*MediaInfo, instagramURL string) {
	post := LookupInstagramPost(instagramURL)
	caption := instagramPostCaption(post, instagramURL)
	isSpoiler := post.Gate.BlursMedia()

	for _, slide := range slides {
		slide.URL = instagramURL
		slide.Spoiler = isSpoiler
	}

	slides[0].Caption = caption
}
