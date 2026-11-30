package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wujunwei928/parse-video/parser"
)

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
	for _, tc := range []struct {
		location string
		status   int
	}{{post, 200}, {"https://other.example/post", 502}} {
		e.mediaClient = func([]string) *http.Client { return &http.Client{Transport: redirectTransport{tc.location}} }
		w := httptest.NewRecorder()
		e.extract(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"https://xhslink.cn/o/sample"}`)))
		if w.Code != tc.status {
			t.Fatalf("unexpected response %d", w.Code)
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
	w := httptest.NewRecorder()
	e.extract(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"https://v.douyin.com/example/"}`)))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "desktop_unavailable") {
		t.Fatalf("expected a client-safe configuration error, got %d %s", w.Code, w.Body.String())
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
	if w.Code != http.StatusOK {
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
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"分享笔记 `+share+`，打开查看"}`)))
	var result struct {
		ID    string
		Items []struct {
			Kind   string
			Number int
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.ID == "" || len(result.Items) != 3 ||
		result.Items[1].Kind != "image" || result.Items[1].Number != 2 || result.Items[2].Kind != "live" ||
		strings.Contains(w.Body.String(), origin.URL) {
		t.Fatalf("bad gallery response %d %s", w.Code, w.Body.String())
	}
	download := "/api/extract/" + result.ID + "/1"
	w = httptest.NewRecorder()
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
	for _, tc := range []struct {
		text   string
		status int
	}{
		{"no link", 400}, {"https://unknown.example/video/1", 422},
		{"https://www.bilibili.com/video/example", 502},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"`+tc.text+`"}`)))
		if w.Code != tc.status {
			t.Errorf("%s returned %d", tc.text, w.Code)
		}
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
		w := httptest.NewRecorder()
		e.extract(w, httptest.NewRequest("POST", "/api/extract", strings.NewReader(`{"text":"https://v.douyin.com/example/"}`)))
		if w.Code != 200 || len(e.results) != 1 {
			t.Fatal("expected a temporary download ticket")
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if len(e.results) != 0 {
			t.Fatal("an idle service kept media details after the download ticket expired")
		}
	})
}
