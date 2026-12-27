package rss

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string) (*http.Response, error) {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

const (
	hnFeedURL = "https://hnrss.org/newest?q=%22coding+agent%22+OR+MCP&points=50"
	hnHits    = `{"hits":[
{"objectID":"1","title":"Older","url":"https://ex.com/a","author":"ann","created_at_i":1793606400},
{"objectID":"2","title":"Ask HN: newer","url":null,"story_text":"<p>Hi</p>","author":"bob","created_at_i":1793610000}]}`
)

func hnSource(limit int, search func(*http.Request) (*http.Response, error), feed func(*http.Request) (*http.Response, error)) *Source {
	return New(Params{SourceID: 7, Name: "hn", Config: Config{URL: hnFeedURL, Limit: limit},
		Client: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "hn.algolia.com" {
				return search(r)
			}
			return feed(r)
		})}})
}

func TestHNRSSFallsBackToSearch(t *testing.T) {
	feeds := 0
	s := hnSource(1, func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if q.Get("query") != `"coding agent" MCP` || q.Get("optionalWords") != q.Get("query") || q.Get("tags") != "story" ||
			!strings.Contains(q.Get("numericFilters"), "points>=50") {
			t.Errorf("search query = %v", q)
		}
		return reply(200, hnHits)
	}, func(*http.Request) (*http.Response, error) { feeds++; return reply(502, "") })
	items, err := s.Fetch(context.Background(), time.Unix(1793600000, 0))
	if err != nil || len(items) != 1 {
		t.Fatalf("items = %v, %v", items, err)
	}
	it := items[0]
	if it.Title != "Ask HN: newer" || it.URL != "https://news.ycombinator.com/item?id=2" || it.ExternalID != it.URL ||
		it.Content != "Hi" || it.Author != "bob" || it.SourceID != 7 {
		t.Errorf("item = %+v", it)
	}
	if feeds != 1 {
		t.Errorf("hnrss calls = %d, want 1", feeds)
	}
}

func TestHNRSSSearchOnlyWhenNeeded(t *testing.T) {
	s := hnSource(0, func(*http.Request) (*http.Response, error) {
		t.Error("search called although hnrss answered")
		return reply(500, "")
	}, func(*http.Request) (*http.Response, error) { return reply(200, atomFeed) })
	if items, err := s.Fetch(context.Background(), now.Add(-48*time.Hour)); err != nil || len(items) == 0 {
		t.Fatalf("items = %v, %v", items, err)
	}
	fail := func(*http.Request) (*http.Response, error) { return reply(502, "") }
	if _, err := hnSource(0, fail, fail).Fetch(context.Background(), now); err == nil ||
		!strings.Contains(err.Error(), "hnrss.org") || !strings.Contains(err.Error(), "hn search") {
		t.Errorf("both down: err = %v", err)
	}
	for _, u := range []string{"https://ex.com/newest?q=a", "https://hnrss.org/frontpage", "https://hnrss.org/newest"} {
		if _, ok := hnSearch(u, now); ok {
			t.Errorf("%s must not use the search API", u)
		}
	}
}

func TestFetchRetriesNetworkError(t *testing.T) {
	old := RetryBase
	RetryBase = time.Millisecond
	defer func() { RetryBase = old }()
	calls := 0
	s := New(Params{Config: Config{URL: "https://ex.com/feed"}, Client: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
		if calls++; calls == 1 {
			return nil, errors.New("connection reset")
		}
		return reply(200, atomFeed)
	})}})
	if _, err := s.Fetch(context.Background(), now); err != nil || calls != 2 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}
