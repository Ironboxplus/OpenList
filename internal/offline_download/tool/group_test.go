package tool

import "testing"

func TestOfflineGroupName(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"magnet:?xt=urn:btih:123456&dn=JOJO+Golden+Wind+BDRip", "JOJO Golden Wind BDRip"},
		{"ed2k://|file|My%20Movie.mkv|12345|ABC|/", "My Movie.mkv"},
		{"https://example.com/files/%E4%B8%AD%E6%96%87%E7%94%B5%E5%BD%B1.mp4?token=abc", "中文电影.mp4"},
		{"", "offline-download"},
	}
	for _, tc := range cases {
		if got := offlineGroupName(tc.url); got != tc.want {
			t.Errorf("offlineGroupName(%q) = %q, want %q", tc.url, got, tc.want)
		}
	}
}
