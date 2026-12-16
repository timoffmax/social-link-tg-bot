package services

// Periodic health probes for the kk redirector services and the InstaFix
// mirror, so an outage is noticed (and the admin alerted) even when there is
// no user traffic. Both kk domains are the same DigitalOcean app behind
// Cloudflare, but they are probed separately in case only one platform's
// resolution breaks.
//
// Probes use their own outage-tracker keys ("<service>-probe"): a probe
// success must never reset failure counts accumulated from real user traffic,
// otherwise a low-traffic outage could stay below the alert threshold forever.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/timoffmax/social-link-bot/config"
)

// Known-stable public posts used as probe targets. If one of these is ever
// deleted, the redirector bounces back to the origin platform and the probe
// raises a false outage alert — replace the shortcode/ID in that case.
const (
	kkInstagramProbeShortcode = "DZW7SUjgcH0"
	instaFixProbeShortcode    = "DgsOjUViDC5"
	kkTikTokProbeVideoID      = "7633407742224469268"
)

// CheckRedirectorHealth probes each kk redirector, InstaFix, vxreddit, facebed, fixthreads and the
// home relay (when configured) once and feeds the shared outage tracker, so
// repeated probe failures alert the admin and a later success sends a
// recovery notice. It also reads the free
// HikerAPI balance (low-balance alert, skip while empty) when HikerAPI is on.
func CheckRedirectorHealth() {
	probeRedirector(
		kkInstagramProbeKey,
		fmt.Sprintf("https://%s/reel/%s/", config.GetKKInstagramHost(), kkInstagramProbeShortcode),
		config.GetKKInstagramHost(),
		"instagram.com",
	)

	// The first slide of a public carousel: a 302 to the Instagram CDN.
	probeRedirector(
		instaFixProbeKey,
		fmt.Sprintf("https://%s/images/%s/1", config.GetInstaFixHost(), instaFixProbeShortcode),
		config.GetInstaFixHost(),
		"instagram.com",
	)

	probeRedirector(
		kkTikTokProbeKey,
		fmt.Sprintf("https://www.%s/@i/video/%s", config.GetKKTikTokHost(), kkTikTokProbeVideoID),
		config.GetKKTikTokHost(),
		"tiktok.com",
	)

	probeVxreddit()
	probeFacebed()
	probeFixthreads()
	probeRelay()
	CheckHikerBalance()
	RefreshApifyUsage()
}

// facebedProbePostID is a public photo post. Replace it if it is deleted: the
// probe then gets the login card or Facebook's placeholder image and raises a
// false outage alert that names the probe post.
const facebedProbePostID = "122230350002349005"

// facebedProbePostURL is the Facebook link of the probe post.
const facebedProbePostURL = "https://www.facebook.com/61560470154730/posts/" + facebedProbePostID

// probeFacebed checks that facebed still reads a known public photo the way
// a user's link is read (HTTP 200, facebed's site name, the requested post,
// an og:image) and that the photo downloads as an image from the CDN.
func probeFacebed() {
	service := facebedProbeKey
	ctx := context.Background()
	extractor := NewFacebookFacebedExtractor("")
	// Probes share SharedHTTPClient (its timeout, and the tests' transport).
	extractor.photoClient = SharedHTTPClient
	err := extractor.checkHealth(ctx, facebedProbePostURL)

	if err != nil {
		message := fmt.Sprintf("probe: %v", err)
		log.Printf("🩺 [%s] probe failed: %v", service, err)
		ReportServiceFailure(service, message)
	}

	if err == nil {
		log.Printf("🩺 [%s] probe OK", service)
		ReportServiceSuccess(service)
	}
}

// fixthreadsProbePostPath is a photo post hidden from logged-out viewers, so
// the probe also tests fixthreads' session; replace it if it is deleted.
const fixthreadsProbePostPath = "@workation_memes/post/DgTEx7WjeJA"

// fixthreadsControlPostPath is a public post that fixthreads reads without
// its session; replace it if it is deleted. When fixthreads redirects the
// probe post, the probe reads this post to tell where the fault is.
const fixthreadsControlPostPath = "@zuck/post/Ddt7cL5EfUG"

// probeFixthreads checks that fixthreads still reads the hidden probe post
// and that its photo downloads from the CDN.
func probeFixthreads() {
	service := fixthreadsProbeKey
	ctx := context.Background()
	extractor := NewThreadsExtractor("")
	err := extractor.checkFixthreadsHealth(ctx, fixthreadsProbePostPath)

	if err != nil {
		cause := fixthreadsProbeCause(ctx, extractor, err)
		message := fmt.Sprintf("probe (post %s): %v%s", fixthreadsProbePostPath, err, cause)
		log.Printf("🩺 [%s] probe failed: %v", service, err)
		ReportServiceFailure(service, message)
	}

	if err == nil {
		log.Printf("🩺 [%s] probe OK", service)
		ReportServiceSuccess(service)
	}
}

// fixthreadsProbeCause reads the public control post when fixthreads
// redirected the probe post and returns the alert's verdict on which of the
// two is at fault; "" for any other probe failure.
func fixthreadsProbeCause(ctx context.Context, extractor *ThreadsExtractor, probeErr error) string {
	result := ""
	isRedirect := errors.Is(probeErr, ErrThreadsPostUnavailable)

	if isRedirect == true {
		_, controlErr := extractor.readFixthreadsPostPath(ctx, fixthreadsControlPostPath)
		result = fixthreadsControlVerdict(controlErr)
	}

	return result
}

// fixthreadsControlVerdict words the control post's result: read (the probe
// post or fixthreads' session for hidden posts is at fault), redirected too
// (fixthreads is down, or the control post is gone) or failed some other way.
func fixthreadsControlVerdict(controlErr error) string {
	isRead := (controlErr == nil)
	isRedirect := errors.Is(controlErr, ErrThreadsPostUnavailable)
	result := fmt.Sprintf("; the public post %s failed too: %v", fixthreadsControlPostPath, controlErr)

	if isRead == true {
		result = fmt.Sprintf("; fixthreads still reads the public post %s, so the probe post is gone (replace it) or fixthreads lost its session for hidden posts", fixthreadsControlPostPath)
	}

	if isRedirect == true {
		result = fmt.Sprintf("; fixthreads redirects the public post %s too, so fixthreads itself is down (or that public post is gone: replace it)", fixthreadsControlPostPath)
	}

	return result
}

// vxredditProbePath is a known-stable public video post used to verify that
// vxreddit still resolves and re-serves Reddit video. Replace if it is deleted.
const vxredditProbePath = "/r/Damnthatsinteresting/comments/1upqcgf/"

// probeVxreddit checks that vxreddit still advertises a proxied video for a
// known post, feeding the shared outage tracker under its own probe key.
func probeVxreddit() {
	service := vxredditProbeKey
	probeURL := "https://" + config.GetVxredditHost() + vxredditProbePath

	req, err := http.NewRequest("GET", probeURL, nil)

	if err != nil {
		return
	}

	req.Header.Set("User-Agent", redirectorBotUserAgent)

	resp, err := SharedHTTPClient.Do(req)

	if err != nil {
		log.Printf("🩺 [%s] probe request failed: %v", service, err)
		ReportServiceFailure(service, fmt.Sprintf("probe request failed: %v", err))

		return
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Printf("🩺 [%s] probe failed: HTTP %d", service, resp.StatusCode)
		ReportServiceFailure(service, fmt.Sprintf("probe HTTP %d", resp.StatusCode))

		return
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))

	if strings.Contains(string(body), `property="og:video"`) == false {
		log.Printf("🩺 [%s] probe failed: no og:video in response", service)
		ReportServiceFailure(service, "no og:video in probe response")

		return
	}

	log.Printf("🩺 [%s] probe OK", service)
	ReportServiceSuccess(service)
}

// probeRedirector fetches a known-good post with the bot UA exactly like the
// real extractors do (following redirects to the CDN), and validates the
// response with the same rules — final host off the redirector and origin,
// media content-type, and a plausible amount of body bytes — so failure modes
// on the CDN hop (e.g. datacenter-IP blocks) and interstitial redirects are
// detected too. Only the first ~10KB of the body are read.
func probeRedirector(service, probeURL, redirectorHost, originDomain string) {
	req, err := http.NewRequest("GET", probeURL, nil)

	if err != nil {
		return
	}

	req.Header.Set("User-Agent", redirectorBotUserAgent)

	resp, err := SharedHTTPClient.Do(req)

	if err != nil {
		log.Printf("🩺 [%s] probe request failed: %v", service, err)
		ReportServiceFailure(service, fmt.Sprintf("probe request failed: %v", err))

		return
	}

	defer resp.Body.Close()

	err = validateProbeResponse(resp, redirectorHost, originDomain)

	if err != nil {
		log.Printf("🩺 [%s] probe failed: %v", service, err)
		ReportServiceFailure(service, fmt.Sprintf("probe: %v", err))

		return
	}

	log.Printf("🩺 [%s] probe OK", service)
	ReportServiceSuccess(service)
}

// validateProbeResponse applies the traffic-equivalent media validation to a
// probe response, reading just enough of the body to pass the size threshold.
func validateProbeResponse(resp *http.Response, redirectorHost, originDomain string) error {
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("expected 200 after redirects, got HTTP %d", resp.StatusCode)
	}

	finalURL := ""

	if (resp.Request != nil) && (resp.Request.URL != nil) {
		finalURL = resp.Request.URL.String()
	}

	contentType := resp.Header.Get("Content-Type")

	read, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, redirectorMinMediaSize+1))

	return validateRedirectorMedia(redirectorHost, originDomain, finalURL, contentType, read)
}
