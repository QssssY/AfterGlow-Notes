package main

import "testing"

func TestDesktopDouyinMatchesRequestedPost(t *testing.T) {
	const payload = `{"aweme_list":[{"aweme_id":"17","desc":"recommended","video":{"play_addr":{"url_list":["https://v1.douyinvod.com/unrelated"]}}},{"aweme_id":"18","desc":"requested","video":{"play_addr":{"url_list":["https://v2.douyinvod.com/requested"]}}}]}`
	got := douyinDesktopMedia([]byte(payload), "18")
	if got == nil || got.Title != "requested" || got.VideoUrl != "https://v2.douyinvod.com/requested" {
		t.Fatalf("wrong work: %+v", got)
	}
	if douyinDesktopMedia([]byte(payload), "19") != nil {
		t.Fatal("accepted an unrelated work")
	}
}
