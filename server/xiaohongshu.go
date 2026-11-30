package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/wujunwei928/parse-video/parser"
	"golang.org/x/net/html"
)

// Adapt parse-video's mobile and desktop note mappings to keep each signed image
// URL intact. Reconstructing a ci.xiaohongshu.com URL loses the CDN signature.
func parsePublicPost(ctx context.Context, link string) (*parser.VideoParseInfo, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(u.Hostname(), "www.xiaohongshu.com") {
		switch strings.ToLower(u.Hostname()) {
		case "v.douyin.com", "www.douyin.com", "www.iesdouyin.com":
			// Reserve most of the request budget for rendering if the mobile page stalls.
			mobile, cancel := context.WithTimeout(ctx, 6*time.Second)
			info, err := parser.ParseVideoShareUrlContext(mobile, link)
			cancel()
			if err == nil || ctx.Err() != nil {
				return info, err
			}
			return desktopDouyin(ctx, u)
		}
		return parser.ParseVideoShareUrlContext(ctx, link)
	}
	client := parser.NewMediaClient([]string{link})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", parser.DefaultUserAgent)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errors.New("note unavailable")
	}
	return readPublicNote(res.Body)
}

func readPublicNote(page io.Reader) (*parser.VideoParseInfo, error) {
	const maxSize = 16 << 20
	b, err := io.ReadAll(io.LimitReader(page, maxSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxSize {
		return nil, errors.New("note page exceeds size limit")
	}
	tokens := html.NewTokenizer(bytes.NewReader(b))
	var note gjson.Result
	for {
		kind := tokens.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind != html.StartTagToken {
			continue
		}
		tag, _ := tokens.TagName()
		if string(tag) != "script" || tokens.Next() != html.TextToken {
			continue
		}
		script := strings.TrimSpace(string(tokens.Text()))
		name, state, ok := strings.Cut(script, "=")
		if !ok || strings.TrimSpace(name) != "window.__INITIAL_STATE__" {
			continue
		}
		note = gjson.Get(state, "noteData.data.noteData")
		if !note.IsObject() {
			id := gjson.Get(state, "note.currentNoteId").String()
			note = gjson.Get(state, "note.noteDetailMap").Map()[id].Get("note")
		}
		if note.IsObject() {
			break
		}
	}
	if !note.IsObject() {
		return nil, errors.New("no public note data")
	}

	info := &parser.VideoParseInfo{Title: note.Get("title").String()}
	info.Author.Name = note.Get("user.nickName").String()
	if info.Author.Name == "" {
		info.Author.Name = note.Get("user.nickname").String()
	}
	info.VideoUrl = note.Get("video.media.stream.h265.0.masterUrl").String()
	if info.VideoUrl == "" {
		info.VideoUrl = note.Get("video.media.stream.h264.0.masterUrl").String()
	}
	for _, img := range note.Get("imageList").Array() {
		src := img.Get("urlDefault").String()
		if src == "" {
			src = img.Get("url").String()
		}
		if src == "" {
			return nil, errors.New("note image has no URL")
		}
		if info.VideoUrl != "" {
			info.CoverUrl = src
			break
		}
		info.Images = append(info.Images, parser.ImgInfo{Url: src, LivePhotoUrl: img.Get("stream.h264.0.masterUrl").String()})
	}
	return info, nil
}
