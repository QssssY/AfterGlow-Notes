package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wujunwei928/parse-video/parser"
)

// Keep signed query parameters intact when people paste a whole share message.
var shareLink = regexp.MustCompile(`(?i)https?\\?://[^\s<>"，。；、！？【】（）《》「」]+`)
var filenameUnsafe = regexp.MustCompile(`[[:cntrl:]<>:"/\\|?*]+`)
var singleByteRange = regexp.MustCompile(`^bytes=(?:[0-9]+-[0-9]*|-[0-9]+)$`)

func init() {
	// Current Kuaishou app links can redirect to this official mobile share host.
	// Register it before any parse starts so the upstream redirect policy also recognizes it.
	platform := parser.VideoSourceInfoMapping[parser.SourceKuaiShou]
	platform.VideoShareUrlDomain = append(platform.VideoShareUrlDomain, "m.gifshow.com")
	parser.VideoSourceInfoMapping[parser.SourceKuaiShou] = platform
}

type extractedItem struct {
	Kind   string `json:"kind"`
	Number int    `json:"number,omitempty"`
	url    string
}

// A download needs the attachment name, media addresses, and origin until expiry.
type downloadTicket struct {
	title   string
	items   []extractedItem
	expires time.Time
	referer string
	timer   *time.Timer
}

// Only a recent parse can issue a download. Share links and CDN URLs stay in memory.
type extractor struct {
	parse       func(context.Context, string) (*parser.VideoParseInfo, error)
	mediaClient func([]string) *http.Client
	parsing     chan struct{}
	downloads   chan struct{}
	mu          sync.Mutex
	results     map[string]downloadTicket
}

func newExtractor() *extractor {
	return &extractor{
		parse: parsePublicPost, mediaClient: parser.NewMediaClient,
		parsing: make(chan struct{}, 4), downloads: make(chan struct{}, 12),
		results: make(map[string]downloadTicket),
	}
}

func (e *extractor) register(mux *http.ServeMux, s *server) {
	mux.HandleFunc("/api/extract", s.cors(e.extract))
	mux.HandleFunc("/api/extract/{id}/{index}", s.cors(e.download))
}

// Xiaohongshu short links issue a signed public post URL. Hand the complete URL
// to the note parser as a fresh request, just like opening the shared post itself.
func (e *extractor) parseShare(ctx context.Context, source *url.URL) (*parser.VideoParseInfo, error) {
	host := strings.ToLower(source.Hostname())
	if host != "xhslink.cn" && host != "xhslink.com" {
		return e.parse(ctx, source.String())
	}
	client := e.mediaClient([]string{source.String()})
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	post, err := res.Location()
	if err != nil || res.StatusCode < 300 || res.StatusCode >= 400 ||
		!parser.IsSupportedShareURL(post.String()) || !strings.EqualFold(post.Hostname(), "www.xiaohongshu.com") {
		return nil, errors.New("invalid Xiaohongshu share destination")
	}
	return e.parse(ctx, post.String())
}

func (e *extractor) extract(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	var input struct {
		Text string `json:"text"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || json.Unmarshal(raw, &input) != nil {
		fail(w, 400, "invalid input")
		return
	}
	link := strings.TrimRight(shareLink.FindString(input.Text), ".,;!?)']}")
	// Some share messages escape the colon after the scheme. Preserve the path and signed query.
	if schemeEnd := strings.Index(link, ":"); schemeEnd > 0 && link[schemeEnd-1] == '\\' {
		link = link[:schemeEnd-1] + link[schemeEnd:]
	}
	if link == "" {
		fail(w, 400, "missing link")
		return
	}
	if !parser.IsSupportedShareURL(link) {
		fail(w, 422, "unsupported link")
		return
	}
	select {
	case e.parsing <- struct{}{}:
		defer func() { <-e.parsing }()
	default:
		fail(w, 429, "busy")
		return
	}
	// Leave time to return a readable error before the server's 30s write deadline.
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	source, _ := url.Parse(link) // Already validated by IsSupportedShareURL.
	info, err := e.parseShare(ctx, source)
	if errors.Is(err, errDesktopBusy) {
		fail(w, 429, "busy")
		return
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		fail(w, 503, "desktop_unavailable")
		return
	}
	if errors.Is(err, context.DeadlineExceeded) {
		fail(w, 504, "upstream timeout")
		return
	}
	if err != nil || info == nil {
		fail(w, 502, "media unavailable")
		return
	}
	ticket := downloadTicket{title: info.Title, expires: time.Now().Add(15 * time.Minute),
		referer: source.Scheme + "://" + source.Host + "/"}
	if source.Hostname() == "b23.tv" || source.Hostname() == "bilibili.com" || strings.HasSuffix(source.Hostname(), ".bilibili.com") {
		ticket.referer = "https://www.bilibili.com/"
	}
	switch strings.ToLower(source.Hostname()) {
	case "v.douyin.com", "www.douyin.com", "www.iesdouyin.com":
		ticket.referer = "https://www.douyin.com/"
	case "xhslink.cn", "xhslink.com", "www.xiaohongshu.com":
		ticket.referer = "https://www.xiaohongshu.com/"
	}
	add := func(kind string, number int, rawURL string) {
		u, err := url.Parse(rawURL)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil {
			// A streaming playlist alone is not a downloadable video file.
			p := strings.ToLower(u.Path)
			if !strings.HasSuffix(p, ".m3u8") && !strings.HasSuffix(p, ".mpd") {
				ticket.items = append(ticket.items, extractedItem{kind, number, rawURL})
			}
		}
	}
	add("video", 0, info.VideoUrl)
	for i, img := range info.Images {
		add("image", i+1, img.Url)
		add("live", i+1, img.LivePhotoUrl)
	}
	if len(ticket.items) == 0 {
		fail(w, 502, "no downloadable media")
		return
	}
	if len(info.Images) == 0 {
		add("cover", 0, info.CoverUrl)
	}
	id := rand.Text()
	e.mu.Lock()
	if len(e.results) >= 128 {
		var oldestID string
		for key, v := range e.results {
			if oldestID == "" || v.expires.Before(e.results[oldestID].expires) {
				oldestID = key
			}
		}
		e.results[oldestID].timer.Stop()
		delete(e.results, oldestID)
	}
	// Drop idle tickets at expiry even when no further requests arrive.
	ticket.timer = time.AfterFunc(time.Until(ticket.expires), func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		delete(e.results, id)
	})
	e.results[id] = ticket
	e.mu.Unlock()
	writeJSON(w, 200, map[string]any{"id": id, "source": link, "title": info.Title,
		"author": info.Author.Name, "items": ticket.items})
}

// mediaFormat checks the bytes before promising an attachment, since a CDN can
// return a login page with HTTP 200, or serve a real image as octet-stream.
func mediaFormat(b []byte, image bool) (string, string) {
	typ := http.DetectContentType(b)
	if len(b) >= 12 && string(b[4:8]) == "ftyp" {
		switch string(b[8:12]) {
		case "avif", "avis":
			typ = "image/avif"
		case "heic", "heix", "hevc", "hevx":
			typ = "image/heic"
		case "mif1", "msf1":
			typ = "image/heif"
		case "qt  ":
			typ = "video/quicktime"
		}
	}
	if len(b) >= 4 && string(b[:4]) == "FLV\x01" {
		typ = "video/x-flv"
	}
	if strings.HasPrefix(typ, "image/") != image {
		return "", ""
	}
	ext := map[string]string{"video/mp4": "mp4", "video/webm": "webm", "video/quicktime": "mov",
		"video/x-flv": "flv", "image/jpeg": "jpg", "image/png": "png", "image/gif": "gif",
		"image/webp": "webp", "image/avif": "avif", "image/heic": "heic", "image/heif": "heif"}[typ]
	return typ, ext
}

func (e *extractor) download(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet {
		fail(w, 405, "GET required")
		return
	}
	e.mu.Lock()
	result, ok := e.results[r.PathValue("id")]
	e.mu.Unlock()
	if !ok || !time.Now().Before(result.expires) {
		http.Error(w, "下载链接已过期，请返回重新提取。 / Link expired. Extract again.", 410)
		return
	}
	i, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || i < 0 || i >= len(result.items) {
		http.NotFound(w, r)
		return
	}
	select {
	case e.downloads <- struct{}{}:
		defer func() { <-e.downloads }()
	default:
		http.Error(w, "下载繁忙，请稍后重试。 / Downloads busy. Try again.", 429)
		return
	}
	item := result.items[i]
	client := e.mediaClient([]string{item.url})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, item.url, nil)
	if err != nil {
		http.Error(w, "Invalid media URL", 502)
		return
	}
	req.Header.Set("Referer", result.referer)
	req.Header.Set("User-Agent", parser.DefaultUserAgent)
	isImage := item.Kind == "cover" || item.Kind == "image"
	preview := r.URL.Query().Get("preview") == "1"
	byteRange := r.Header.Get("Range")
	if preview && !isImage && byteRange != "" {
		if !singleByteRange.MatchString(byteRange) {
			http.Error(w, "Expected a single byte range", 416)
			return
		}
		req.Header.Set("Range", byteRange)
		req.Header.Set("Accept-Encoding", "identity")
	}
	res, err := client.Do(req)
	if err != nil {
		http.Error(w, "无法读取媒体文件。 / Media unavailable.", 502)
		return
	}
	defer res.Body.Close()
	partial := req.Header.Get("Range") != "" && res.StatusCode == http.StatusPartialContent
	if req.Header.Get("Range") != "" && res.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", res.Header.Get("Content-Range"))
		http.Error(w, "Range unavailable", 416)
		return
	}
	if res.StatusCode != 200 && !partial {
		http.Error(w, "平台拒绝下载，请重新提取。 / Download unavailable. Extract again.", 502)
		return
	}
	reader := bufio.NewReader(res.Body)
	signature := reader
	// A seek or a two-byte Safari probe cannot identify the format from its own body.
	if partial && (byteRange != "bytes=0-" || !strings.HasPrefix(res.Header.Get("Content-Range"), "bytes 0-")) {
		probe := req.Clone(r.Context())
		probe.Header.Set("Range", "bytes=0-511")
		prefix, err := client.Do(probe)
		if err != nil {
			http.Error(w, "Media header unavailable", 502)
			return
		}
		defer prefix.Body.Close()
		if prefix.StatusCode != 200 && !(prefix.StatusCode == 206 && strings.HasPrefix(prefix.Header.Get("Content-Range"), "bytes 0-")) {
			http.Error(w, "Invalid media header response", 502)
			return
		}
		signature = bufio.NewReader(prefix.Body)
	}
	header, err := signature.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		http.Error(w, "Media read failed", 502)
		return
	}
	typ, ext := mediaFormat(header, isImage)
	if ext == "" {
		http.Error(w, "平台没有返回可保存的媒体文件。 / Unsupported media format.", 502)
		return
	}
	name := []rune(strings.TrimSpace(filenameUnsafe.ReplaceAllString(result.title, "_")))
	name = name[:min(len(name), 50)]
	filename := strings.TrimSpace(fmt.Sprintf("%s %s", string(name), item.Kind))
	if item.Number > 0 {
		filename += fmt.Sprintf("-%02d", item.Number)
	}
	disposition := "attachment"
	if preview {
		disposition = "inline"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename + "." + ext}))
	w.Header().Set("Content-Type", typ)
	if res.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(res.ContentLength, 10))
	}
	if preview && !isImage && (partial || res.Header.Get("Accept-Ranges") == "bytes") {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	if partial {
		w.Header().Set("Content-Range", res.Header.Get("Content-Range"))
		w.WriteHeader(http.StatusPartialContent)
	}
	if _, err := io.Copy(&progressWriter{w: w, rc: http.NewResponseController(w)}, reader); err != nil {
		panic(http.ErrAbortHandler)
	}
}
