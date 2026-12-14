package services

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"time"
)

// instagramShareLinkPattern matches the app's /share/ links, which carry no
// shortcode and redirect to the post.
var instagramShareLinkPattern = regexp.MustCompile(`^https?://(?:www\.|m\.)?instagram\.com/share/`)

const (
	// instagramShareUserAgent gets the post redirect in one hop.
	instagramShareUserAgent = "facebookexternalhit/1.1"

	// instagramShareMaxHops caps the redirects read to reach the post.
	instagramShareMaxHops = 3

	// instagramShareTimeout bounds the whole resolution.
	instagramShareTimeout = 10 * time.Second
)

// ResolveInstagramShareURL turns an Instagram /share/ link into the canonical
// post URL, so the chain and the gated and reel-video steps all see its type
// and shortcode; any other URL, or a share link that does not resolve, comes
// back unchanged.
func ResolveInstagramShareURL(ctx context.Context, rawURL string) string {
	result := rawURL
	isShareLink := instagramShareLinkPattern.MatchString(rawURL)

	if isShareLink == true {
		result = resolveShareRedirects(ctx, rawURL)
	}

	return result
}

// resolveShareRedirects reads the redirects of a share link until one names a
// post.
func resolveShareRedirects(ctx context.Context, shareURL string) string {
	result := shareURL
	var err error
	nextURL := shareURL
	postURL := ""
	hopCtx, cancel := context.WithTimeout(ctx, instagramShareTimeout)

	defer cancel()

	for hop := 0; hop < instagramShareMaxHops; hop++ {
		nextURL, err = readShareRedirect(hopCtx, nextURL)

		if err != nil {
			break
		}

		postURL, err = canonicalInstagramPostURL(nextURL)

		if err == nil {
			break
		}
	}

	if postURL == "" {
		log.Printf("⚠️ [instagram-share] cannot resolve %s: %v", shareURL, err)
	}

	if postURL != "" {
		log.Printf("🔗 [instagram-share] %s is %s", shareURL, postURL)
		result = postURL
	}

	return result
}

// readShareRedirect requests a URL without following its redirect and returns
// the absolute Location.
func readShareRedirect(ctx context.Context, rawURL string) (string, error) {
	result := ""
	var resp *http.Response
	client := &http.Client{Transport: SharedHTTPClient.Transport, Timeout: SharedHTTPClient.Timeout, CheckRedirect: stopAtFirstRedirect}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)

	if err == nil {
		req.Header.Set("User-Agent", instagramShareUserAgent)
		resp, err = client.Do(req)
	}

	if err == nil {
		resp.Body.Close()

		location, locationErr := resp.Location()
		err = locationErr

		if err != nil {
			err = fmt.Errorf("HTTP %d without a redirect", resp.StatusCode)
		}

		if err == nil {
			result = location.String()
		}
	}

	return result, err
}
