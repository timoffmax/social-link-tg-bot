package services

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	instaFixTestHost      = "uuinstagram.com"
	instaFixTestCDNHost   = "scontent.cdninstagram.com"
	instaFixTestShortcode = "DgsOjUViDC5"
	instaFixTestPostURL   = "https://www.instagram.com/p/" + instaFixTestShortcode + "/"
)

// instaFixStub answers like an InstaFix mirror for a post of Slides slides,
// the Instagram CDN and the oEmbed API.
type instaFixStub struct {
	Slides       int
	FailCDN      map[int]bool
	HangCDN      map[int]bool
	SlideAnswer  map[int]http.HandlerFunc
	FirstAnswer  http.HandlerFunc
	OEmbedStatus int
	OEmbedBody   string

	mu        sync.Mutex
	asked     []int
	userAgent string
}

func (s *instaFixStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Host {
	case instaFixTestHost:
		s.serveSlide(w, r)
	case instaFixTestCDNHost:
		s.serveCDN(w, r)
	case "i.instagram.com":
		s.serveOEmbed(w)
	default:
		http.NotFound(w, r)
	}
}

func (s *instaFixStub) serveSlide(w http.ResponseWriter, r *http.Request) {
	prefix := "/images/" + instaFixTestShortcode + "/"
	index, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, prefix))

	if (strings.HasPrefix(r.URL.Path, prefix) == false) || (err != nil) {
		http.NotFound(w, r)

		return
	}

	s.mu.Lock()
	s.asked = append(s.asked, index)
	s.userAgent = r.UserAgent()
	s.mu.Unlock()

	switch {
	case (index == 1) && (s.FirstAnswer != nil):
		s.FirstAnswer(w, r)
	case s.SlideAnswer[index] != nil:
		s.SlideAnswer[index](w, r)
	case index <= s.Slides:
		http.Redirect(w, r, fmt.Sprintf("https://%s/v/t51.82787-15/slide%d.jpg?oe=1", instaFixTestCDNHost, index), http.StatusFound)
	default:
		w.WriteHeader(http.StatusOK)
	}
}

func (s *instaFixStub) serveCDN(w http.ResponseWriter, r *http.Request) {
	index, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v/t51.82787-15/slide"), ".jpg"))

	if s.HangCDN[index] == true {
		<-r.Context().Done()

		return
	}

	if s.FailCDN[index] == true {
		http.Error(w, "gone", http.StatusForbidden)

		return
	}

	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(probeMediaPayload)
}

func (s *instaFixStub) serveOEmbed(w http.ResponseWriter) {
	status := s.OEmbedStatus
	body := s.OEmbedBody

	if status == 0 {
		status = http.StatusOK
		body = `{"version":"1.0","author_name":"abandonedmovies","title":"Eight photos"}`
	}

	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (s *instaFixStub) askedSlides() []int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]int(nil), s.asked...)
}

// serveInstaFix points both shared clients at the stub and resets the
// InstaFix tracker entry.
func serveInstaFix(t *testing.T, stub *instaFixStub) *InstagramInstaFixExtractor {
	t.Setenv("INSTAFIX_HOST", instaFixTestHost)
	probeForgetTrackerState(t, instaFixServiceName)
	probeServeHTTPS(t, stub)
	savedDownloadClient := SharedDownloadClient
	SharedDownloadClient = SharedHTTPClient

	t.Cleanup(func() {
		SharedDownloadClient = savedDownloadClient
	})

	return NewInstagramInstaFixExtractor(t.TempDir())
}

func countTempFiles(t *testing.T, dir string) int {
	entries, err := os.ReadDir(dir)

	if err != nil {
		t.Fatalf("read temp dir: %v", err)
	}

	return len(entries)
}

func TestInstaFixReturnsEverySlideInOrderUntilTheEmptyAnswer(t *testing.T) {
	stub := &instaFixStub{Slides: 8}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(media) != 8 {
		t.Fatalf("got %d slides, want 8", len(media))
	}

	for i, item := range media {
		wantSuffix := fmt.Sprintf("_%d.jpg", (i + 1))

		if (item.Type != MediaTypePhoto) || (strings.HasSuffix(item.Filename, wantSuffix) == false) || (item.URL != instaFixTestPostURL) || (item.VideoCover == true) || (item.Spoiler == true) {
			t.Fatalf("slide %d: unexpected %+v", (i + 1), item)
		}
	}

	if strings.Contains(media[0].Caption, "abandonedmovies") == false {
		t.Fatalf("the first slide must carry the author caption, got %q", media[0].Caption)
	}

	for _, item := range media[1:] {
		isBareLink := strings.HasPrefix(item.Caption, "🔗") && (strings.Contains(item.Caption, "abandonedmovies") == false)

		if (isBareLink == false) || (strings.Contains(media[0].Caption, item.Caption) == false) {
			t.Fatalf("later slides must carry only the original link, got %q", item.Caption)
		}
	}

	if got := fmt.Sprint(stub.askedSlides()); got != "[1 2 3 4 5 6 7 8 9]" {
		t.Fatalf("asked slides %s, want 1..9", got)
	}

	if stub.userAgent != redirectorBotUserAgent {
		t.Fatalf("sent User-Agent %q, want the bot one", stub.userAgent)
	}

	if got := probeTrackerFailures(instaFixServiceName); got != 0 {
		t.Fatalf("the empty end answer must not count as a failure, tracker holds %d", got)
	}
}

func TestInstaFixReturnsASinglePost(t *testing.T) {
	stub := &instaFixStub{Slides: 1}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 1) {
		t.Fatalf("got %d slide(s), err %v; want one", len(media), err)
	}
}

func TestInstaFixStopsAtInstagramsCarouselMaximum(t *testing.T) {
	stub := &instaFixStub{Slides: 25}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != instaFixMaxSlides) {
		t.Fatalf("got %d slides, err %v; want %d", len(media), err, instaFixMaxSlides)
	}

	for _, index := range stub.askedSlides() {
		if index > instaFixMaxSlides {
			t.Fatalf("asked slide %d past the cap", index)
		}
	}
}

func TestInstaFixSkipsASlideWhoseDownloadFails(t *testing.T) {
	stub := &instaFixStub{Slides: 8, FailCDN: map[int]bool{4: true}}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 7) {
		t.Fatalf("got %d slides, err %v; want 7", len(media), err)
	}

	for i, item := range media {
		slide := (i + 1)

		if slide >= 4 {
			slide++
		}

		if strings.HasSuffix(item.Filename, fmt.Sprintf("_%d.jpg", slide)) == false {
			t.Fatalf("item %d is %s, want slide %d", (i + 1), item.Filename, slide)
		}
	}

	if got := countTempFiles(t, extractor.tempDir); got != 7 {
		t.Fatalf("the failed slide must leave no file, temp dir holds %d", got)
	}
}

func TestInstaFixKeepsTheSlidesBeforeALaterMirrorFailure(t *testing.T) {
	failure := func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "scrapeFromGQL is blocked", http.StatusInternalServerError)
	}
	stub := &instaFixStub{Slides: 8, SlideAnswer: map[int]http.HandlerFunc{4: failure}}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 3) {
		t.Fatalf("got %d slides, err %v; want the first 3", len(media), err)
	}

	if got := fmt.Sprint(stub.askedSlides()); got != "[1 2 3 4]" {
		t.Fatalf("asked slides %s, want 1..4", got)
	}
}

func TestInstaFixFailedSlideDownloadsAreNotAnOutage(t *testing.T) {
	stub := &instaFixStub{Slides: 2, FailCDN: map[int]bool{1: true, 2: true}}
	extractor := serveInstaFix(t, stub)

	_, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if errors.Is(err, errInstaFixSlideDownload) == false {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := probeTrackerFailures(instaFixServiceName); got != 0 {
		t.Fatalf("tracker holds %d failure(s), want none", got)
	}
}

func TestInstaFixStopsAtItsBudgetAndKeepsTheSlidesBefore(t *testing.T) {
	savedBudget := instaFixBudget
	instaFixBudget = 500 * time.Millisecond

	t.Cleanup(func() {
		instaFixBudget = savedBudget
	})

	stub := &instaFixStub{Slides: 8, HangCDN: map[int]bool{2: true}}
	extractor := serveInstaFix(t, stub)
	started := time.Now()

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 1) {
		t.Fatalf("got %d slides, err %v; want the first", len(media), err)
	}

	if elapsed := time.Since(started); elapsed > (5 * time.Second) {
		t.Fatalf("took %s, want the budget to stop it", elapsed)
	}

	if got := fmt.Sprint(stub.askedSlides()); got != "[1 2]" {
		t.Fatalf("asked slides %s, want 1..2", got)
	}
}

func TestInstaFixFirstSlideFailureFailsAndCountsAsAnOutage(t *testing.T) {
	stub := &instaFixStub{Slides: 8, FirstAnswer: func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "scrapeFromGQL is blocked", http.StatusInternalServerError)
	}}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err == nil) || (media != nil) {
		t.Fatalf("expected a failure, got %d slides", len(media))
	}

	if got := probeTrackerFailures(instaFixServiceName); got != 1 {
		t.Fatalf("tracker holds %d failure(s), want 1", got)
	}

	if got := countTempFiles(t, extractor.tempDir); got != 0 {
		t.Fatalf("a failure must leave no file, temp dir holds %d", got)
	}
}

func TestInstaFixSkippedFirstSlideLeavesNoFileAndTheCaptionMoves(t *testing.T) {
	stub := &instaFixStub{Slides: 8, FailCDN: map[int]bool{1: true}}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 7) {
		t.Fatalf("got %d slides, err %v; want 7", len(media), err)
	}

	if (strings.HasSuffix(media[0].Filename, "_2.jpg") == false) || (strings.Contains(media[0].Caption, "abandonedmovies") == false) {
		t.Fatalf("the first item must be slide 2 with the author caption, got %+v", media[0])
	}

	if got := countTempFiles(t, extractor.tempDir); got != 7 {
		t.Fatalf("the failed slide must leave no file, temp dir holds %d", got)
	}
}

func TestInstaFixTreatsAPageOnItsOwnHostAsAnOutage(t *testing.T) {
	stub := &instaFixStub{Slides: 8, FirstAnswer: func(w http.ResponseWriter, r *http.Request) {
		probeWriteHTML(w, "<html>Post not found</html>")
	}}
	extractor := serveInstaFix(t, stub)

	_, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err == nil) || (probeTrackerFailures(instaFixServiceName) != 1) {
		t.Fatalf("a 200 page must fail and count once, err %v", err)
	}
}

func TestInstaFixMissingPostIsNotAnOutage(t *testing.T) {
	answers := map[string]http.HandlerFunc{
		"not found": func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "post not found", http.StatusInternalServerError)
		},
		"origin bounce": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, instaFixTestPostURL, http.StatusFound)
		},
	}

	for name, answer := range answers {
		t.Run(name, func(t *testing.T) {
			stub := &instaFixStub{Slides: 8, FirstAnswer: answer}
			extractor := serveInstaFix(t, stub)

			_, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)
			isKnown := errors.Is(err, errInstaFixPostNotFound) || errors.Is(err, errRedirectorOriginBounce)

			if isKnown == false {
				t.Fatalf("unexpected error: %v", err)
			}

			if got := probeTrackerFailures(instaFixServiceName); got != 0 {
				t.Fatalf("tracker holds %d failure(s), want none", got)
			}
		})
	}
}

func TestInstaFixBlursEverySlideOfAGatedPost(t *testing.T) {
	stub := &instaFixStub{Slides: 3, OEmbedStatus: http.StatusBadRequest, OEmbedBody: gateAgeLimitedBody}
	extractor := serveInstaFix(t, stub)

	media, err := extractor.ExtractMedia(context.Background(), instaFixTestPostURL)

	if (err != nil) || (len(media) != 3) {
		t.Fatalf("got %d slides, err %v", len(media), err)
	}

	for i, item := range media {
		if item.Spoiler == false {
			t.Fatalf("slide %d is not blurred", (i + 1))
		}
	}
}

func TestInstagramChainStartsWithInstaFixOnlyForPosts(t *testing.T) {
	cases := map[string][]ExtractionMethod{
		"https://www.instagram.com/p/DgsOjUViDC5/":      {MethodInstaFix, MethodKKInstagram, MethodInstagramOG},
		"https://www.instagram.com/user/p/DgsOjUViDC5/": {MethodInstaFix, MethodKKInstagram, MethodInstagramOG},
		"https://www.instagram.com/reel/DesQ0ptp04D/":   {MethodKKInstagram, MethodInstagramOG},
		"https://www.instagram.com/reels/DesQ0ptp04D/":  {MethodKKInstagram, MethodInstagramOG},
		"https://www.instagram.com/tv/DesQ0ptp04D/":     {MethodKKInstagram, MethodInstagramOG},
		"https://www.instagram.com/share/BAZdPRgB_I":    {MethodKKInstagram, MethodInstagramOG},
	}

	for rawURL, want := range cases {
		strategy := GetExtractionStrategy(rawURL)

		if (fmt.Sprint(strategy.Methods) != fmt.Sprint(want)) || (strategy.Sequential == false) {
			t.Errorf("%s: got %v (sequential %v), want %v", rawURL, strategy.Methods, strategy.Sequential, want)
		}
	}
}
