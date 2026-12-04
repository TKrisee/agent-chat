package service

import "testing"

func TestStalledReceiptContentEncoding(t *testing.T) {
	for _, tc := range []struct {
		name, media, content string
		want                 bool
	}{
		{"tsv", "text/tab-separated-values", "header\tvalue\ncell\t2\n", true},
		{"json", "application/json; charset=utf-8", "{\n  \"example\": \"á\"\n}\n", true},
		{"invalid encoding", "text/plain", "\xff", false},
		{"control", "text/plain", "example\x00", false},
		{"bidi", "text/plain", "example\u202e", false},
		{"other encoding", "text/plain; charset=iso-8859-1", "example", false},
		{"html", "text/html", "<p>Example</p>", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readableStalledReceiptContent(tc.media, []byte(tc.content)); got != tc.want {
				t.Fatalf("readable = %v, want %v", got, tc.want)
			}
		})
	}
}
