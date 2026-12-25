package openlist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

func TestOpenListLinkPreservesUserAgent(t *testing.T) {
	var upstreamUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamUA = r.UserAgent()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"message":"success","data":{"raw_url":"https://cdn.example/file.txt"}}`))
	}))
	t.Cleanup(srv.Close)

	prev := base.RestyClient
	base.RestyClient = resty.New().SetTimeout(5 * time.Second)
	t.Cleanup(func() { base.RestyClient = prev })

	d := &OpenList{Addition: Addition{Address: srv.URL, PassUAToUpsteam: true}}
	link, err := d.Link(context.Background(), &model.Object{Path: "/file.txt"}, model.LinkArgs{Header: http.Header{}})
	if err != nil {
		t.Fatalf("Link: %v", err)
	}
	if got := link.Header.Get("User-Agent"); got != base.UserAgent || got != upstreamUA {
		t.Fatalf("link User-Agent = %q, upstream = %q, want %q", got, upstreamUA, base.UserAgent)
	}
}
