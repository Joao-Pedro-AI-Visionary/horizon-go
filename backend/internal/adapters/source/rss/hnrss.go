package rss

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jpdev/horizon-go/internal/adapters/source/internal/textutil"
	"github.com/jpdev/horizon-go/internal/domain"
)

// hnrss.org is a community service that is often overloaded (502 or no answer
// at all). Its /newest searches come from the public Hacker News search API,
// so when it fails the same search is sent there directly.
const (
	hnrssHost      = "hnrss.org"
	hnSearchURL    = "https://hn.algolia.com/api/v1/search_by_date"
	hnItemURL      = "https://news.ycombinator.com/item?id="
	hnSearchHits   = 50
	hnrssMaxWait   = 10 * time.Second // leaves time for the search API
	hnrssOrKeyword = " OR "
)

// hnSearch translates a hnrss /newest?q=...&points=N feed URL to the search
// API; ok is false for any other URL.
func hnSearch(feedURL string, since time.Time) (string, bool) {
	u, err := url.Parse(feedURL)
	if err != nil || !strings.EqualFold(u.Hostname(), hnrssHost) || strings.Trim(u.Path, "/") != "newest" {
		return "", false
	}
	in := u.Query()
	q := strings.TrimSpace(in.Get("q"))
	if q == "" {
		return "", false
	}
	out := url.Values{"tags": {"story"}, "hitsPerPage": {strconv.Itoa(hnSearchHits)}}
	if strings.Contains(q, hnrssOrKeyword) {
		q = strings.ReplaceAll(q, hnrssOrKeyword, " ")
		out.Set("optionalWords", q)
	}
	out.Set("query", q)
	filters := []string{"created_at_i>=" + strconv.FormatInt(since.Unix(), 10)}
	if n, err := strconv.Atoi(in.Get("points")); err == nil && n > 0 {
		filters = append(filters, "points>="+strconv.Itoa(n))
	}
	out.Set("numericFilters", strings.Join(filters, ","))
	return hnSearchURL + "?" + out.Encode(), true
}

// fetchHN reads the hnrss feed once and, if that fails, the search API.
func (s *Source) fetchHN(ctx context.Context, since time.Time, searchURL string) ([]domain.Item, error) {
	fctx, cancel := context.WithTimeout(ctx, hnrssMaxWait)
	items, err := s.fetchFeed(fctx, since, 1)
	cancel()
	if err == nil || ctx.Err() != nil {
		return items, err
	}
	items, serr := s.searchHN(ctx, since, searchURL)
	if serr != nil {
		return nil, errors.Join(err, serr)
	}
	slog.Info("hnrss unavailable, used the Hacker News search API", "source", s.name, "items", len(items), "err", err)
	return items, nil
}

func (s *Source) searchHN(ctx context.Context, since time.Time, searchURL string) ([]domain.Item, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("hn search: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hn search: status %d", resp.StatusCode)
	}
	var out struct {
		Hits []struct {
			ID        string `json:"objectID"`
			Title     string `json:"title"`
			URL       string `json:"url"`
			Author    string `json:"author"`
			Text      string `json:"story_text"`
			CreatedAt int64  `json:"created_at_i"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBodyBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("hn search: decode: %w", err)
	}
	fetchedAt := time.Now().UTC()
	var items []domain.Item
	for _, h := range out.Hits {
		published := time.Unix(h.CreatedAt, 0).UTC()
		if h.ID == "" || h.Title == "" || published.Before(since) {
			continue
		}
		link := h.URL
		if link == "" {
			link = hnItemURL + h.ID
		}
		items = append(items, domain.Item{
			SourceID:    s.sourceID,
			ExternalID:  hnItemURL + h.ID, // the GUID hnrss uses
			URL:         link,
			Title:       h.Title,
			Content:     textutil.Truncate(textutil.StripHTML(h.Text), maxContentRunes),
			Author:      h.Author,
			PublishedAt: published,
			FetchedAt:   fetchedAt,
		})
	}
	return s.newest(items), nil
}
