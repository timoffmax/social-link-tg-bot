package services

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestShareLinkResolvesToTheCanonicalPost(t *testing.T) {
	probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/share/BAZdPRgB_I":
			http.Redirect(w, r, "/share/BAZdPRgB_I/", http.StatusFound)
		case "/share/BAZdPRgB_I/":
			http.Redirect(w, r, "https://www.instagram.com/p/DgsOjUViDC5/?cnvx=abc", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))

	got := ResolveInstagramShareURL(context.Background(), "https://www.instagram.com/share/BAZdPRgB_I")

	if got != "https://www.instagram.com/p/DgsOjUViDC5/" {
		t.Fatalf("got %q", got)
	}
}

func TestShareLinkToAReelResolvesToTheReel(t *testing.T) {
	probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://www.instagram.com/reel/DesQ0ptp04D/?igsh=x", http.StatusFound)
	}))

	got := ResolveInstagramShareURL(context.Background(), "https://www.instagram.com/share/reel/BAabc/")

	if got != "https://www.instagram.com/reel/DesQ0ptp04D/" {
		t.Fatalf("got %q", got)
	}
}

func TestUnresolvedShareLinkComesBackUnchanged(t *testing.T) {
	probeServeHTTPS(t, http.HandlerFunc(http.NotFound))
	shareURL := "https://www.instagram.com/share/BAZdPRgB_I"

	if got := ResolveInstagramShareURL(context.Background(), shareURL); got != shareURL {
		t.Fatalf("got %q", got)
	}
}

func TestOtherLinksAreNotRequested(t *testing.T) {
	var requests atomic.Int32
	probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
	}))
	postURL := "https://www.instagram.com/p/DgsOjUViDC5/"

	if got := ResolveInstagramShareURL(context.Background(), postURL); (got != postURL) || (requests.Load() != 0) {
		t.Fatalf("got %q after %d request(s)", got, requests.Load())
	}
}

func TestTypedShareLinkFollowsItsSlashHopToThePost(t *testing.T) {
	probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/share/p/BAxyz":
			http.Redirect(w, r, "/share/p/BAxyz/", http.StatusFound)
		case "/share/p/BAxyz/":
			http.Redirect(w, r, "https://www.instagram.com/p/DgsOjUViDC5/", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))

	got := ResolveInstagramShareURL(context.Background(), "https://www.instagram.com/share/p/BAxyz")

	if got != "https://www.instagram.com/p/DgsOjUViDC5/" {
		t.Fatalf("got %q", got)
	}
}

func TestShareLinkHasNoPostPath(t *testing.T) {
	for _, rawURL := range []string{
		"https://www.instagram.com/share/p/BAxyz/",
		"https://www.instagram.com/share/reel/BAxyz/",
		"https://www.instagram.com/share/BAxyz",
	} {
		if postType, shortcode := instagramPostPath(rawURL); (postType != "") || (shortcode != "") {
			t.Fatalf("%s: got %q %q", rawURL, postType, shortcode)
		}
	}
}

func TestUnresolvedTypedShareLinkSkipsInstaFix(t *testing.T) {
	methods := instagramExtractionMethods("https://www.instagram.com/share/p/BAxyz/")

	for _, method := range methods {
		if method == MethodInstaFix {
			t.Fatalf("got %v", methods)
		}
	}
}

func TestUserPostPathKeepsItsShortcode(t *testing.T) {
	postType, shortcode := instagramPostPath("https://www.instagram.com/ferax.studio/p/DgsOjUViDC5/")

	if (postType != "p") || (shortcode != "DgsOjUViDC5") {
		t.Fatalf("got %q %q", postType, shortcode)
	}
}
