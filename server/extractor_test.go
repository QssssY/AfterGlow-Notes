package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wujunwei928/parse-video/parser"
)

func submitAndWait(t *testing.T, mux http.Handler, text, requestID string) (int, extractionResult, string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"text": text, "requestId": requestID})
	if err != nil {
		t.Fatal(err)
	}
	accepted := httptest.NewRecorder()
	mux.ServeHTTP(accepted, httptest.NewRequest(http.MethodPost, "/api/extract", bytes.NewReader(body)))
	if accepted.Code != http.StatusAccepted {
		return accepted.Code, extractionResult{}, ""
	}
	var acknowledgement struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(accepted.Body.Bytes(), &acknowledgement); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		poll := httptest.NewRecorder()
		mux.ServeHTTP(poll, httptest.NewRequest(http.MethodGet, "/api/extract/"+acknowledgement.Job, nil))
		if poll.Code != http.StatusAccepted {
			var state struct {
				Status string            `json:"status"`
				Error  string            `json:"error"`
				Result *extractionResult `json:"result"`
			}
			if err := json.Unmarshal(poll.Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
			if state.Status == "complete" {
				return accepted.Code, *state.Result, ""
			}
			if state.Status == "failed" {
				return accepted.Code, extractionResult{}, state.Error
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("extraction job did not finish")
	return 0, extractionResult{}, ""
}

func TestExtractionSurvivesCanceledRequestAndDuplicateSubmit(t *testing.T) {
	e := newExtractor()
	started := make(chan struct{})
	parseCalls := make(chan struct{}, 2)
	resume := make(chan struct{})
	parserContextDone := make(chan struct{}, 1)
	e.parse = func(ctx context.Context, _ string) (*parser.VideoParseInfo, error) {
		parseCalls <- struct{}{}
		close(started)
		select {
		case <-ctx.Done():
			parserContextDone <- struct{}{}
			return nil, ctx.Err()
		case <-resume:
			return &parser.VideoParseInfo{VideoUrl: "https://media.example/video.mp4"}, nil
		}
	}
	mux := http.NewServeMux()
	e.register(mux, &server{})
	body, err := json.Marshal(map[string]string{
		"text": "https://v.douyin.com/example/", "requestId": "background-request-0001",
	})
	if err != nil {
		t.Fatal(err)
	}
	requestContext, cancel := context.WithCancel(context.Background())
	accepted := httptest.NewRecorder()
	mux.ServeHTTP(accepted, httptest.NewRequest(http.MethodPost, "/api/extract", bytes.NewReader(body)).WithContext(requestContext))
	cancel()
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("expected the server to accept a background job, got %d %s", accepted.Code, accepted.Body.String())
	}
	var first struct {
		Job string `json:"job"`
	}
	if err := json.Unmarshal(accepted.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	<-started
	select {
	case <-parserContextDone:
		t.Fatal("canceling the phone request canceled the server extraction")
	default:
	}

	duplicate := httptest.NewRecorder()
	mux.ServeHTTP(duplicate, httptest.NewRequest(http.MethodPost, "/api/extract", bytes.NewReader(body)))
	var second struct {
		Job string `json:"job"`
	}
	if duplicate.Code != http.StatusAccepted || json.Unmarshal(duplicate.Body.Bytes(), &second) != nil || second.Job != first.Job {
		t.Fatalf("duplicate submission started a different job: %d %s", duplicate.Code, duplicate.Body.String())
	}
	close(resume)
	_, result, failure := submitAndWait(t, mux, "https://v.douyin.com/example/", "background-request-0001")
	if failure != "" || result.ID == "" || len(parseCalls) != 1 {
		t.Fatalf("background extraction did not complete once: result %+v, failure %q, calls %d", result, failure, len(parseCalls))
	}
}

func TestExtractionCacheSkipsRepeatedPlatformParse(t *testing.T) {
	e := newExtractor()
	calls := 0
	e.parse = func(context.Context, string) (*parser.VideoParseInfo, error) {
		calls++
		return &parser.VideoParseInfo{Title: "cached", VideoUrl: "https://media.example/video.mp4"}, nil
	}
	mux := http.NewServeMux()
	e.register(mux, &server{})
	for i := 0; i < 2; i++ {
		_, result, failure := submitAndWait(t, mux, "https://www.douyin.com/video/123456789", fmt.Sprintf("cache-request-%08d", i))
		if failure != "" || result.ID == "" {
			t.Fatalf("cached extraction failed: result %+v, failure %q", result, failure)
		}
	}
	if calls != 1 {
		t.Fatalf("repeated share link parsed %d times, want 1", calls)
	}
}

func TestVideoPreviewRangesAndAttachment(t *testing.T) {
	media := append([]byte("\x00\x00\x00\x18ftypisom\x00\x00\x00\x00mp41iso2"), bytes.Repeat([]byte{0x42}, 1000)...)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "media", time.Time{}, bytes.NewReader(media))
	}))
	defer origin.Close()
	e := newExtractor()
	e.mediaClient = func([]string) *http.Client { return origin.Client() }
	e.results["sample"] = downloadTicket{expires: time.Now().Add(time.Minute), items: []extractedItem{{Kind: "video", url: origin.URL}}}
	mux := http.NewServeMux()
	e.register(mux, &server{})
	for _, tc := range []struct {
		query, byteRange, disposition, contentRange string
		status, start, end                          int
	}{
		{"?preview=1", "", "inline", "", 200, 0, 1024},
		{"?preview=1", "bytes=0-", "inline", "bytes 0-1023/1024", 206, 0, 1024},
		{"?preview=1", "bytes=0-1", "inline", "bytes 0-1/1024", 206, 0, 2},
		{"?preview=1", "bytes=600-799", "inline", "bytes 600-799/1024", 206, 600, 800},
		{"?preview=1", "bytes=5000-", "", "bytes */1024", 416, 0, 0},
		{"", "", "attachment", "", 200, 0, 1024},
	} {
		req := httptest.NewRequest("GET", "/api/extract/sample/0"+tc.query, nil)
		req.Header.Set("Range", tc.byteRange)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.status || w.Header().Get("Content-Range") != tc.contentRange {
			t.Errorf("%s %s: got %d %q", tc.query, tc.byteRange, w.Code, w.Header().Get("Content-Range"))
			continue
		}
		if tc.status != 416 && (w.Header().Get("Content-Type") != "video/mp4" ||
			!strings.HasPrefix(w.Header().Get("Content-Disposition"), tc.disposition+";") ||
			!bytes.Equal(w.Body.Bytes(), media[tc.start:tc.end])) {
			t.Errorf("%s %s: incorrect media response, headers %v", tc.query, tc.byteRange, w.Header())
		}
	}
}

func TestKuaishouMobileShareHost(t *testing.T) {
	if !parser.IsSupportedShareURL("https://m.gifshow.com/fw/photo/abc") {
		t.Fatal("the official mobile destination is not recognized")
	}
}

type redirectTransport struct{ location string }

func (rt redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 302, Header: http.Header{"Location": {rt.location}}, Body: http.NoBody, Request: req}, nil
}

func TestXiaohongshuShortLink(t *testing.T) {
	const post = "https://www.xiaohongshu.com/discovery/item/abc?xsec_token=a%2Fb"
	e := newExtractor()
	calls := 0
	e.parse = func(_ context.Context, link string) (*parser.VideoParseInfo, error) {
		calls++
		if link != post {
			t.Fatalf("parser received %q, want the signed post link", link)
		}
		return &parser.VideoParseInfo{Images: []parser.ImgInfo{{Url: "https://images.example/one"}}}, nil
	}
	mux := http.NewServeMux()
	e.register(mux, &server{})
	for i, tc := range []struct {
		location string
		failed   bool
	}{{post, false}, {"https://other.example/post", true}} {
		e.mediaClient = func([]string) *http.Client { return &http.Client{Transport: redirectTransport{tc.location}} }
		_, result, failure := submitAndWait(t, mux, "https://xhslink.cn/o/sample", fmt.Sprintf("xhs-request-%08d", i))
		if tc.failed && failure == "" || !tc.failed && (failure != "" || result.ID == "") {
			t.Fatalf("unexpected result %+v, failure %q", result, failure)
		}
	}
	if calls != 1 {
		t.Fatalf("unexpected parse count %d", calls)
	}
	for _, result := range e.results {
		if result.referer != "https://www.xiaohongshu.com/" {
			t.Fatalf("incorrect origin for image CDN: %q", result.referer)
		}
	}
}

func TestDouyinBrowserUnavailable(t *testing.T) {
	e := newExtractor()
	e.parse = func(context.Context, string) (*parser.VideoParseInfo, error) {
		return nil, exec.ErrNotFound
	}
	_, failure := e.extractLink(context.Background(), "https://v.douyin.com/example/")
	if failure != "desktop_unavailable" {
		t.Fatalf("expected a client-safe configuration error, got %q", failure)
	}
}

func TestEscapedShareLinkScheme(t *testing.T) {
	e := newExtractor()
	const want = "https://v.douyin.com/example/"
	e.parse = func(_ context.Context, link string) (*parser.VideoParseInfo, error) {
		if link != want {
			t.Fatalf("parsed %q, want %q", link, want)
		}
		return &parser.VideoParseInfo{VideoUrl: "https://media.example/video.mp4"}, nil
	}
	w := httptest.NewRecorder()
	e.extract(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"示例 https\\://v.douyin.com/example/ 复制此链接"}`)))
	var result extractionResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Source != want {
		t.Fatalf("escaped share link: %d %s", w.Code, w.Body.String())
	}
}

func TestExtractorGalleryDownload(t *testing.T) {
	const share = "https://www.xiaohongshu.com/explore/abc?xsec_token=a~b%2Fc&xsec_source=share"
	const body = "\x89PNG\r\n\x1a\nimage-content"
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/second" {
			http.Error(w, "wrong item", 404)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte(body))
	}))
	defer origin.Close()
	e := newExtractor()
	e.parse = func(_ context.Context, link string) (*parser.VideoParseInfo, error) {
		if link != share {
			t.Fatalf("lost share parameters: %q", link)
		}
		return &parser.VideoParseInfo{Title: "相册", Images: []parser.ImgInfo{
			{Url: origin.URL + "/first"}, {Url: origin.URL + "/second", LivePhotoUrl: origin.URL + "/clip"},
		}}, nil
	}
	e.mediaClient = func([]string) *http.Client { return origin.Client() }
	mux := http.NewServeMux()
	e.register(mux, &server{})
	code, result, failure := submitAndWait(t, mux, `分享笔记 `+share+`，打开查看`, "gallery-request-0001")
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusAccepted || failure != "" || result.ID == "" || len(result.Items) != 3 ||
		result.Items[1].Kind != "image" || result.Items[1].Number != 2 || result.Items[2].Kind != "live" ||
		strings.Contains(string(encoded), origin.URL) {
		t.Fatalf("bad gallery response %d %+v failure %q", code, result, failure)
	}
	download := "/api/extract/" + result.ID + "/1"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", download, nil))
	if w.Code != 200 || w.Body.String() != body || !strings.Contains(w.Header().Get("Content-Disposition"), ".png") {
		t.Fatalf("incorrect attachment %d %v", w.Code, w.Header())
	}
	entry := e.results[result.ID]
	entry.expires = time.Now().Add(-time.Second)
	e.results[result.ID] = entry
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", download, nil))
	if w.Code != http.StatusGone {
		t.Fatalf("expired download returned %d", w.Code)
	}
}

func TestExtractorRejectsUnusableResults(t *testing.T) {
	e := newExtractor()
	calls := 0
	e.parse = func(context.Context, string) (*parser.VideoParseInfo, error) {
		calls++
		return &parser.VideoParseInfo{CoverUrl: "https://example.com/cover.jpg"}, nil
	}
	mux := http.NewServeMux()
	e.register(mux, &server{})
	for i, tc := range []struct {
		text string
		code int
	}{
		{"no link", http.StatusBadRequest}, {"https://unknown.example/video/1", http.StatusUnprocessableEntity},
	} {
		w := httptest.NewRecorder()
		body, _ := json.Marshal(map[string]string{"text": tc.text, "requestId": fmt.Sprintf("invalid-request-%08d", i)})
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/extract", bytes.NewReader(body)))
		if w.Code != tc.code {
			t.Errorf("%s returned %d", tc.text, w.Code)
		}
	}
	code, _, failure := submitAndWait(t, mux, "https://www.bilibili.com/video/example", "unusable-request-0001")
	if code != http.StatusAccepted || failure == "" {
		t.Fatalf("accepted unusable result with status %d and failure %q", code, failure)
	}
	if calls != 1 {
		t.Fatalf("unexpected upstream requests: %d", calls)
	}
}

func TestIdleExtractorForgetsExpiredDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newExtractor()
		e.parse = func(context.Context, string) (*parser.VideoParseInfo, error) {
			return &parser.VideoParseInfo{VideoUrl: "https://media.example/video.mp4"}, nil
		}
		mux := http.NewServeMux()
		e.register(mux, &server{})
		code, result, failure := submitAndWait(t, mux, "https://v.douyin.com/example/", "expiry-request-0001")
		if code != http.StatusAccepted || failure != "" || result.ID == "" || len(e.results) != 1 {
			t.Fatal("expected a temporary download ticket")
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if len(e.results) != 0 {
			t.Fatal("an idle service kept media details after the download ticket expired")
		}
	})
}
