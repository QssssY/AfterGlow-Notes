package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/tidwall/gjson"
	"github.com/wujunwei928/parse-video/parser"
)

var douyinPostPath = regexp.MustCompile(`^/(?:share/)?(?:video|note|slides)/(\d{1,20})/?$`)
var desktopSlot = make(chan struct{}, 1)
var errDesktopBusy = errors.New("desktop extractor busy")

// Open only the official desktop URL constructed from a validated numeric post ID.
func desktopDouyin(ctx context.Context, share *url.URL) (*parser.VideoParseInfo, error) {
	if share.Hostname() == "v.douyin.com" {
		client := parser.NewMediaClient([]string{share.String()})
		defer client.CloseIdleConnections()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, share.String(), nil)
		if err != nil {
			return nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		res.Body.Close()
		share, err = res.Location()
		if err != nil {
			return nil, err
		}
		if res.StatusCode < 300 || res.StatusCode >= 400 {
			return nil, errors.New("expected a share redirect")
		}
	}
	parts := douyinPostPath.FindStringSubmatch(share.Path)
	if len(parts) != 2 || (share.Hostname() != "www.iesdouyin.com" && share.Hostname() != "www.douyin.com") {
		return nil, errors.New("missing Douyin post ID")
	}
	id := parts[1]
	select {
	case desktopSlot <- struct{}{}:
		defer func() { <-desktopSlot }()
	default:
		return nil, errDesktopBusy
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.Flag("no-sandbox", false))
	if path := os.Getenv("AFTERGLOW_BROWSER"); path != "" {
		opts = append(opts, chromedp.ExecPath(path))
	}
	allocator, release := chromedp.NewExecAllocator(ctx, opts...)
	defer release()
	tab, closeTab := chromedp.NewContext(allocator)
	defer closeTab()

	// The page also preloads recommendations. Only read completed post-detail
	// responses from Douyin; the payload must contain the requested post ID.
	pending := make(map[network.RequestID]bool)
	ready := make(chan network.RequestID, 8)
	err := chromedp.Listen(tab, func(event any) {
		switch ev := event.(type) {
		case *network.EventResponseReceived:
			u, err := url.Parse(ev.Response.URL)
			if err == nil && ev.Response.Status == 200 && u.Host == "www.douyin.com" &&
				(u.Path == "/aweme/v1/web/aweme/detail/" || u.Path == "/aweme/v1/web/aweme/related/") {
				pending[ev.RequestID] = true
			}
		case *network.EventLoadingFailed:
			delete(pending, ev.RequestID)
		case *network.EventLoadingFinished:
			if pending[ev.RequestID] && ev.EncodedDataLength < 8<<20 {
				select {
				case ready <- ev.RequestID:
				default:
				}
			}
			delete(pending, ev.RequestID)
		}
	})
	if err != nil {
		return nil, err
	}
	if _, err := chromedp.Call(tab, network.Enable, network.EnableParams{}); err != nil {
		return nil, err
	}
	if _, err := chromedp.Call(tab, page.Navigate, page.NavigateParams{URL: "https://www.douyin.com/video/" + id}); err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tab.Done():
			return nil, tab.Err()
		case request := <-ready:
			res, err := chromedp.Call(tab, network.GetResponseBody, network.GetResponseBodyParams{RequestID: request})
			if err != nil {
				return nil, err
			}
			if info := douyinDesktopMedia(res.Body, id); info != nil {
				return info, nil
			}
		}
	}
}

func douyinDesktopMedia(body []byte, id string) *parser.VideoParseInfo {
	root := gjson.ParseBytes(body)
	posts := append(root.Get("aweme_list").Array(), root.Get("aweme_detail"))
	for _, post := range posts {
		if post.Get("aweme_id").String() != id {
			continue
		}
		info := &parser.VideoParseInfo{Title: post.Get("desc").String()}
		info.Author.Name = post.Get("author.nickname").String()
		for _, image := range post.Get("images").Array() {
			link := image.Get("url_list.0").String()
			if link == "" {
				return nil
			}
			info.Images = append(info.Images, parser.ImgInfo{Url: link, LivePhotoUrl: image.Get("video.play_addr.url_list.0").String()})
		}
		if len(info.Images) > 0 {
			return info
		}
		for _, item := range post.Get("video.play_addr.url_list").Array() {
			link, err := url.Parse(item.String())
			if err == nil && link.Scheme == "https" && strings.HasSuffix(link.Hostname(), ".douyinvod.com") {
				info.VideoUrl = link.String()
				info.CoverUrl = post.Get("video.cover.url_list.0").String()
				return info
			}
		}
	}
	return nil
}
