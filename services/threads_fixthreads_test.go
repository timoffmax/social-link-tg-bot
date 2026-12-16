package services

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// fixthreadsPostEmbed is a fixthreads page of a reply with an avatar, an
// escaped caption with a mention and a hashtag, a photo and a video of its
// own and a quoted post's photo; {{BASE}} is the instance, {{CODE}} the post.
const fixthreadsPostEmbed = `<html><head><meta property="og:title" content="@fox.com on Threads">
<script id="discord:component-embed" type="application/json">{"component":{"type":17,"components":[
{"type":9,"components":[
{"type":10,"content":"### [@fox.com](https://www.threads.com/@fox.com)"},
{"type":10,"content":"-# ↩️ Replying to **[@parent.one](https://www.threads.com/@parent.one/post/PARENT1)**\n> parent \\*text\\* [@zuck](https://www.threads.com/@zuck)\n>\n> line two"},
{"type":10,"content":"Hi [@zuck](https://www.threads.com/@zuck) \\*bold\\* a\\_b \\[x\\] [#tag](https://www.threads.com/search?q=tag&serp_type=tags)\nline two"}],
"accessory":{"type":11,"media":{"url":"{{BASE}}/m/{{CODE}}/a.jpg"}}},
{"type":14,"divider":false,"spacing":2},
{"type":12,"items":[{"media":{"url":"{{BASE}}/m/{{CODE}}/0.jpg"}},{"media":{"url":"{{BASE}}/m/{{CODE}}/1.mp4"}}]},
{"type":14,"divider":true,"spacing":2},
{"type":9,"components":[{"type":10,"content":"-# ↪️ Quoting\n**[@other](https://www.threads.com/@other/post/QQQ)**"},{"type":10,"content":"> quoted"}],"accessory":{"type":11,"media":{"url":"{{BASE}}/m/{{CODE}}/qa.jpg"}}},
{"type":12,"items":[{"media":{"url":"{{BASE}}/m/{{CODE}}/q0.jpg"}}]},
{"type":10,"content":"❤️ **1** · 💬 **2**"},
{"type":1,"components":[{"type":2,"style":5,"label":"Open on Threads","url":"https://www.threads.com/@fox.com/post/{{CODE}}"},{"type":2,"style":5,"label":"@fox.com","url":"https://www.threads.com/@fox.com"}]}
]}}</script></head></html>`

// fixthreadsQuoteOnlyEmbed is a post without avatar, text or media of its
// own that only quotes another post.
const fixthreadsQuoteOnlyEmbed = `<script id="discord:component-embed" type="application/json">{"component":{"type":17,"components":[
{"type":10,"content":"### [@fox.com](https://www.threads.com/@fox.com)"},
{"type":10,"content":"-# (no text)"},
{"type":14,"divider":true,"spacing":2},
{"type":10,"content":"-# ↪️ Quoting\n**[@other](https://www.threads.com/@other)**"},
{"type":1,"components":[{"type":2,"style":5,"label":"Open on Threads","url":"https://www.threads.com/@fox.com/post/CODE123"}]}
]}}</script>`

// fixthreadsTestCDN is the post-photo path the test slots redirect under.
const fixthreadsTestCDN = "{{BASE}}/v/t51.2885-15"

// fixthreadsTestPostURL is the user's link of the test post.
const fixthreadsTestPostURL = "https://www.threads.com/@fox.com/post/CODE123?xmt=1"

// fixthreadsTestPage fills the post fixture for an instance and a post code.
func fixthreadsTestPage(base, code string) string {
	page := strings.ReplaceAll(fixthreadsPostEmbed, "{{BASE}}", base)
	result := strings.ReplaceAll(page, "{{CODE}}", code)

	return result
}

// serveFixthreads answers the post page with page (a redirect when it is
// ""), every media slot with a redirect to slotTarget and every other path
// with media bytes.
func serveFixthreads(t *testing.T, page, slotTarget string) *httptest.Server {
	var server *httptest.Server

	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isPost := strings.Contains(r.URL.Path, "/post/")
		isSlot := strings.HasPrefix(r.URL.Path, "/m/")
		target := strings.ReplaceAll(slotTarget, "{{BASE}}", server.URL)

		if (isPost == true) && (page == "") {
			http.Redirect(w, r, "https://www.threads.com"+r.URL.Path, http.StatusFound)
		}

		if (isPost == true) && (page != "") {
			fmt.Fprint(w, strings.ReplaceAll(page, "{{BASE}}", server.URL))
		}

		if isSlot == true {
			http.Redirect(w, r, target+r.URL.Path, http.StatusFound)
		}

		if (isPost == false) && (isSlot == false) {
			w.Write([]byte("media-bytes"))
		}
	}))
	t.Cleanup(server.Close)

	return server
}

// newTestFixthreadsExtractor points fixthreads at server and accepts its own
// host as the media CDN.
func newTestFixthreadsExtractor(t *testing.T, server *httptest.Server) *ThreadsExtractor {
	extractor := newTestThreadsExtractor(t, server)
	extractor.fxBase = server.URL
	extractor.fxMediaDomains = []string{"127.0.0.1"}
	extractor.fxMediaScheme = "http"

	return extractor
}

func TestFixthreadsPageGivesAuthorPlainTextAndOwnMediaInOrder(t *testing.T) {
	page := fixthreadsTestPage("https://fx.example", "CODE123")

	post, err := parseFixthreadsPage(page, "CODE123")

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if post.Author != "fox.com" {
		t.Errorf("author %q", post.Author)
	}

	if post.Text != "Hi @zuck *bold* a_b [x] #tag\nline two" {
		t.Errorf("text %q", post.Text)
	}

	isParentOK := (post.Parent != nil) && (post.Parent.Author == "parent.one") && (post.Parent.Text == "parent *text* @zuck\n\nline two")

	if isParentOK == false {
		t.Errorf("parent %+v", post.Parent)
	}

	isOwnMedia := (len(post.Media) == 2) && (post.Media[0].Type == MediaTypePhoto) && (post.Media[1].Type == MediaTypeVideo)

	if (isOwnMedia == false) || (strings.HasSuffix(post.Media[1].URL, "/m/CODE123/1.mp4") == false) {
		t.Errorf("media %+v", post.Media)
	}
}

func TestFixthreadsPageOfAnotherPostFails(t *testing.T) {
	page := fixthreadsTestPage("https://fx.example", "OTHER99")

	_, err := parseFixthreadsPage(page, "CODE123")

	if errors.Is(err, errFixthreadsOtherPost) == false {
		t.Fatalf("expected errFixthreadsOtherPost, got %v", err)
	}
}

func TestFixthreadsPageWithoutEmbedFails(t *testing.T) {
	_, err := parseFixthreadsPage(`<html><meta property="og:title" content="Threads"></html>`, "CODE123")

	if errors.Is(err, errFixthreadsNoEmbed) == false {
		t.Fatalf("expected errFixthreadsNoEmbed, got %v", err)
	}
}

func TestFixthreadsQuoteOnlyPostIsQuoteOnly(t *testing.T) {
	_, err := parseFixthreadsPage(fixthreadsQuoteOnlyEmbed, "CODE123")

	if errors.Is(err, errThreadsPostQuoteOnly) == false {
		t.Fatalf("expected errThreadsPostQuoteOnly, got %v", err)
	}
}

func TestFixthreadsPostCodeOfAShareLinkIsEmpty(t *testing.T) {
	cases := map[string]string{"@a.b/post/CODE1": "CODE1", "t/CODE2": "CODE2", "share/XYZ": ""}

	for postPath, want := range cases {
		if got := threadsPostCode(postPath); got != want {
			t.Errorf("%s: got %q, want %q", postPath, got, want)
		}
	}
}

func TestFixthreadsDownloadsTheOwnMediaWithTheCaption(t *testing.T) {
	newAlertRecorder(t)
	server := serveFixthreads(t, fixthreadsTestPage("{{BASE}}", "CODE123"), fixthreadsTestCDN)

	media, err := newTestFixthreadsExtractor(t, server).ExtractFixthreads(context.Background(), fixthreadsTestPostURL)

	if (err != nil) || (len(media) != 2) {
		t.Fatalf("expected 2 items, got %d %v", len(media), err)
	}

	if (media[0].Type != MediaTypePhoto) || (media[1].Type != MediaTypeVideo) || (strings.HasSuffix(media[1].Filename, ".mp4") == false) {
		t.Errorf("unexpected media %s %s %s", media[0].Type, media[1].Type, media[1].Filename)
	}

	content, _ := os.ReadFile(media[0].Filename)

	isReplyCaption := strings.Contains(media[0].Caption, "↩️ Replying to") && strings.Contains(media[0].Caption, "<blockquote>parent *text* @zuck")

	if (string(content) != "media-bytes") || (strings.Contains(media[0].Caption, "Hi @zuck") == false) || (isReplyCaption == false) {
		t.Errorf("file %q, caption %q", content, media[0].Caption)
	}

	assertTracked(t, fixthreadsServiceName, serviceOutcomeSuccess, "")
}

func TestFixthreadsMediaOffTheCDNIsRefused(t *testing.T) {
	newAlertRecorder(t)
	server := serveFixthreads(t, fixthreadsTestPage("{{BASE}}", "CODE123"), "http://evil.example")

	_, err := newTestFixthreadsExtractor(t, server).ExtractFixthreads(context.Background(), fixthreadsTestPostURL)

	if errors.Is(err, errFixthreadsOffCDN) == false {
		t.Fatalf("expected errFixthreadsOffCDN, got %v", err)
	}
}

func TestFixthreadsSlotOffTheInstanceIsNotRequested(t *testing.T) {
	newAlertRecorder(t)
	var requested []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.Path)
	}))
	t.Cleanup(other.Close)
	page := fixthreadsTestPage(strings.Replace(other.URL, "127.0.0.1", "localhost", 1), "CODE123")
	server := serveFixthreads(t, page, fixthreadsTestCDN)

	_, err := newTestFixthreadsExtractor(t, server).ExtractFixthreads(context.Background(), fixthreadsTestPostURL)

	if (errors.Is(err, errFixthreadsOffInstance) == false) || (len(requested) != 0) {
		t.Fatalf("expected errFixthreadsOffInstance and no request, got %v %v", err, requested)
	}
}

func TestFixthreadsLinkCardImageIsNotSentAsAPhoto(t *testing.T) {
	newAlertRecorder(t)
	page := strings.Replace(fixthreadsTestPage("{{BASE}}", "CODE123"), `,{"media":{"url":"{{BASE}}/m/CODE123/1.mp4"}}`, "", 1)
	server := serveFixthreads(t, page, "{{BASE}}/emg1/v/t13")

	media, err := newTestFixthreadsExtractor(t, server).ExtractFixthreads(context.Background(), fixthreadsTestPostURL)

	if (err != nil) || (len(media) != 1) || (media[0].Type != MediaTypeText) {
		t.Fatalf("expected one text item, got %+v %v", media, err)
	}
}

func TestFixthreadsCutCaptionLeavesNoMarkdown(t *testing.T) {
	cases := map[string]string{
		"see [@zuck](https://www.threads.com/@zu…": "see @zuck…",
		"see [@zu…": "see @zu…",
		"a \\…":     "a …",
		"done [#tag](https://www.threads.com/search?q=tag) and mo…": "done #tag and mo…",
	}

	for markdown, want := range cases {
		if got := fixthreadsPlainText(markdown); got != want {
			t.Errorf("%q: got %q, want %q", markdown, got, want)
		}
	}
}

func TestFixthreadsCallsReachTheTracker(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantErr     error
		wantOutcome serviceOutcome
		wantCode    string
	}{
		{"redirect back to Threads is not counted", http.StatusFound, "", ErrThreadsPostUnavailable, serviceOutcomeNone, ""},
		{"5xx is a failure", http.StatusBadGateway, "", nil, serviceOutcomeFailure, ServiceErrorHTTP5xx},
		{"page without embed is wrong content", http.StatusOK, "<html></html>", errFixthreadsNoEmbed, serviceOutcomeFailure, ServiceErrorWrongContent},
		{"quote-only post is not counted", http.StatusOK, fixthreadsQuoteOnlyEmbed, errThreadsPostQuoteOnly, serviceOutcomeNone, ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newAlertRecorder(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if c.status == http.StatusFound {
					http.Redirect(w, r, "https://www.threads.com/@fox.com/post/CODE123", http.StatusFound)
				}

				if c.status != http.StatusFound {
					w.WriteHeader(c.status)
					fmt.Fprint(w, c.body)
				}
			}))
			t.Cleanup(server.Close)

			_, err := newTestFixthreadsExtractor(t, server).ExtractFixthreads(context.Background(), fixthreadsTestPostURL)

			if (c.wantErr != nil) && (errors.Is(err, c.wantErr) == false) {
				t.Errorf("expected %v, got %v", c.wantErr, err)
			}

			assertTracked(t, fixthreadsServiceName, c.wantOutcome, c.wantCode)
		})
	}
}

func TestFixthreadsRunsOnlyForAHiddenPost(t *testing.T) {
	hidden := fmt.Errorf("wrapped: %w", ErrThreadsPostUnavailable)
	cases := []struct {
		name        string
		method      ExtractionMethod
		postOutcome error
		wantSkipped bool
	}{
		{"hidden post", MethodThreadsFixthreads, hidden, false},
		{"no post outcome", MethodThreadsFixthreads, nil, true},
		{"quote-only post", MethodThreadsFixthreads, errThreadsPostQuoteOnly, true},
		{"other method", MethodThreadsVxthreads, nil, false},
	}

	for _, c := range cases {
		if got := isHiddenPostSkipped(c.method, c.postOutcome); got != c.wantSkipped {
			t.Errorf("%s: skipped %v, want %v", c.name, got, c.wantSkipped)
		}
	}
}

func TestThreadsStrategyEndsWithFixthreads(t *testing.T) {
	methods := threadsExtractionStrategy().Methods

	if (len(methods) != 3) || (methods[2] != MethodThreadsFixthreads) {
		t.Fatalf("unexpected Threads methods %v", methods)
	}
}

// probeFixthreadsHost and probeFixthreadsCDNHost are the hosts the probe
// reaches; the TLS test server answers both.
const (
	probeFixthreadsHost    = "fixthreads.seria.moe"
	probeFixthreadsCDNHost = "scontent-fra3-1.cdninstagram.com"
	probeFixthreadsCDNPath = "/v/t51.82787-15/probe_n.jpg"
)

// probeFixthreadsCode is the post code of the probe post.
var probeFixthreadsCode = threadsPostCode(fixthreadsProbePostPath)

// probeFixthreadsPageHandler answers like fixthreads for the hidden probe post.
func probeFixthreadsPageHandler(w http.ResponseWriter, r *http.Request) {
	page := fixthreadsTestPage("https://"+probeFixthreadsHost, probeFixthreadsCode)
	probeWriteHTML(w, page)
}

// probeFixthreadsSlotHandler redirects a media slot to the CDN photo.
func probeFixthreadsSlotHandler(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "https://"+probeFixthreadsCDNHost+probeFixthreadsCDNPath, http.StatusFound)
}

// probeFixthreadsImageHandler serves the probe photo like the CDN does.
func probeFixthreadsImageHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Write([]byte("jpeg"))
}

// probeFixthreadsHandler answers the healthy fixthreads probe: page, slot, photo.
func probeFixthreadsHandler(w http.ResponseWriter, r *http.Request) {
	isSlot := strings.HasPrefix(r.URL.Path, "/m/")

	switch {
	case (r.Host == probeFixthreadsHost) && (isSlot == true):
		probeFixthreadsSlotHandler(w, r)
	case r.Host == probeFixthreadsHost:
		probeFixthreadsPageHandler(w, r)
	default:
		probeFixthreadsImageHandler(w, r)
	}
}

func TestProbeFixthreadsOutcomes(t *testing.T) {
	pageTarget := fmt.Sprintf("%s/%s", probeFixthreadsHost, fixthreadsProbePostPath)
	slotTarget := fmt.Sprintf("%s/m/%s/0.jpg", probeFixthreadsHost, probeFixthreadsCode)
	imageTarget := probeFixthreadsCDNHost + probeFixthreadsCDNPath
	controlTarget := fmt.Sprintf("%s/%s", probeFixthreadsHost, fixthreadsControlPostPath)
	pageHandler := probeFixthreadsPageHandler
	slotHandler := probeFixthreadsSlotHandler
	imageHandler := probeFixthreadsImageHandler
	cases := []struct {
		name         string
		pageHandler  http.HandlerFunc
		slotHandler  http.HandlerFunc
		imageHandler http.HandlerFunc
		wantFailure  bool
		wantTargets  []string
	}{
		{name: "hidden post read", pageHandler: pageHandler, slotHandler: slotHandler, imageHandler: imageHandler, wantTargets: []string{pageTarget, slotTarget, imageTarget}},
		{
			name: "redirect back to Threads",
			pageHandler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://www.threads.com/"+fixthreadsProbePostPath, http.StatusFound)
			},
			wantFailure: true,
			wantTargets: []string{pageTarget, controlTarget},
		},
		{
			name:        "slot off the CDN",
			pageHandler: pageHandler,
			slotHandler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://evil.example.com/x.jpg", http.StatusFound)
			},
			wantFailure: true,
			wantTargets: []string{pageTarget, slotTarget},
		},
		{
			name:        "slot is a link card image",
			pageHandler: pageHandler,
			slotHandler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://"+probeFixthreadsCDNHost+"/emg1/v/t13/card.jpg", http.StatusFound)
			},
			wantFailure: true,
			wantTargets: []string{pageTarget, slotTarget},
		},
		{
			name:         "CDN answers HTML",
			pageHandler:  pageHandler,
			slotHandler:  slotHandler,
			imageHandler: func(w http.ResponseWriter, r *http.Request) { probeWriteHTML(w, "<html></html>") },
			wantFailure:  true,
			wantTargets:  []string{pageTarget, slotTarget, imageTarget},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			requests := &probeRequestLog{}
			probeCaptureAdminAlerts(t)
			probeForgetTrackerState(t, fixthreadsProbeKey, fixthreadsServiceName)
			probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.record(r)
				isSlot := strings.HasPrefix(r.URL.Path, "/m/")

				switch {
				case (r.Host == probeFixthreadsHost) && (isSlot == true):
					testCase.slotHandler(w, r)
				case r.Host == probeFixthreadsHost:
					testCase.pageHandler(w, r)
				case r.Host == probeFixthreadsCDNHost:
					testCase.imageHandler(w, r)
				default:
					http.NotFound(w, r)
				}
			}))

			probeFixthreads()

			wantFailures := 0

			if testCase.wantFailure == true {
				wantFailures = 1
			}

			if got := probeTrackerFailures(fixthreadsProbeKey); got != wantFailures {
				t.Errorf("tracker holds %d failure(s), want %d", got, wantFailures)
			}

			if got := probeTrackerFailures(fixthreadsServiceName); got != 0 {
				t.Errorf("the probe must not touch the traffic key, it holds %d", got)
			}

			recorded := requests.snapshot()

			if len(recorded) != len(testCase.wantTargets) {
				t.Fatalf("unexpected probe requests %+v, want %v", recorded, testCase.wantTargets)
			}

			for i, record := range recorded {
				if record.target != testCase.wantTargets[i] {
					t.Errorf("request %d: %+v, want %s", i, record, testCase.wantTargets[i])
				}
			}
		})
	}
}

func TestFixthreadsPostWithoutReplyHasNoParent(t *testing.T) {
	post, err := parseFixthreadsPage(fixthreadsQuoteOnlyEmbed, "")

	if (post.Parent != nil) || (errors.Is(err, errThreadsPostQuoteOnly) == false) {
		t.Fatalf("expected no parent, got %+v %v", post.Parent, err)
	}
}

func TestProbeFixthreadsRedirectAlertNamesTheFault(t *testing.T) {
	probePage := "/" + fixthreadsProbePostPath
	controlPage := "/" + fixthreadsControlPostPath
	controlCode := threadsPostCode(fixthreadsControlPostPath)
	redirect := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://www.threads.com"+r.URL.Path, http.StatusFound)
	}
	cases := []struct {
		name           string
		controlHandler http.HandlerFunc
		wantText       string
	}{
		{
			name: "public post read",
			controlHandler: func(w http.ResponseWriter, r *http.Request) {
				probeWriteHTML(w, fixthreadsTestPage("https://"+probeFixthreadsHost, controlCode))
			},
			wantText: "so the probe post is gone (replace it) or fixthreads lost its session for hidden posts",
		},
		{name: "public post redirected too", controlHandler: redirect, wantText: "so fixthreads itself is down (or that public post is gone: replace it)"},
		{
			name:           "public post fails otherwise",
			controlHandler: func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) },
			wantText:       "failed too: ",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			requests := &probeRequestLog{}
			alerts := probeCaptureAdminAlerts(t)
			probeForgetTrackerState(t, fixthreadsProbeKey, fixthreadsServiceName)
			probeServeHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.record(r)

				switch r.URL.Path {
				case probePage:
					redirect(w, r)
				case controlPage:
					testCase.controlHandler(w, r)
				default:
					http.NotFound(w, r)
				}
			}))

			for i := 0; i < outageAlertThreshold; i++ {
				probeFixthreads()
			}

			text := alerts.textFor("outage:" + fixthreadsProbeKey)

			if strings.Contains(text, testCase.wantText) == false {
				t.Errorf("alert %q does not contain %q", text, testCase.wantText)
			}

			if got := len(requests.snapshot()); got != (2 * outageAlertThreshold) {
				t.Errorf("%d requests, want the probe and the public post per run", got)
			}
		})
	}
}

func TestProbeFixthreadsOtherFailureSkipsThePublicPost(t *testing.T) {
	cause := fixthreadsProbeCause(context.Background(), NewThreadsExtractor(""), errFixthreadsProbeNoMedia)

	if cause != "" {
		t.Fatalf("expected no cause, got %q", cause)
	}
}
