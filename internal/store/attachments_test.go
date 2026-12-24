package store

import "testing"

func TestVideosAndSoundsAreKnownByTheirName(t *testing.T) {
	const binary = "\x00\x00\x00\x20ftypisom\x00\x00\x02\x00"
	for _, test := range []struct{ name, data, mime, kind string }{
		{"clip.mp4", binary, "video/mp4", "video"},
		{"Screen Recording.MOV", binary, "video/mp4", "video"},
		{"shot.wav", binary, "audio/wav", "audio"},
		{"notes.mp4", "not a video", "text/plain; charset=utf-8", "text"},
		{"clip.mp4.bin", binary, "application/octet-stream", "other"},
	} {
		if mime, kind := AttachmentType(test.name, []byte(test.data)); mime != test.mime || kind != test.kind {
			t.Errorf("%s is %s, %s; want %s, %s", test.name, mime, kind, test.mime, test.kind)
		}
	}
}
