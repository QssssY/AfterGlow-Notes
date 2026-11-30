package main

import (
	"strings"
	"testing"
)

func TestNotePreservesSignedAlbumURL(t *testing.T) {
	const image = "https://sns-webpic-qc.xhscdn.com/signed/notes_pre_post/photo!h5_1080jpg"
	info, err := readPublicNote(strings.NewReader(`<script>window.__INITIAL_STATE__={"noteData":{"data":{"noteData":{"title":"Album","imageList":[{"url":"` + image + `","stream":{"h264":[{"masterUrl":"https://example.com/live.mp4"}]}}]}}}}</script>`))
	if err != nil || len(info.Images) != 1 || info.Images[0].Url != image || info.Images[0].LivePhotoUrl == "" {
		t.Fatalf("lost a signed media URL: %v / %v", info, err)
	}
}
