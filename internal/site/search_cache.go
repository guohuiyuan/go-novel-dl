package site

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/guohuiyuan/go-novel-dl/internal/fileutil"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/textconv"
)

const defaultSearchIndexTTL = 7 * 24 * time.Hour

type cachedSearchIndex struct {
	GeneratedAt time.Time            `json:"generated_at"`
	Items       []model.SearchResult `json:"items"`
}

// Keep one immutable index per catalog source. The on-disk JSON stays
// compatible with older clients and can be replaced or removed at any time.
type indexedResult struct {
	model.SearchResult
	title, author, description, latest string
}

func indexResults(items []model.SearchResult) []indexedResult {
	out := make([]indexedResult, len(items))
	for i, item := range items {
		out[i] = indexedResult{
			SearchResult: item,
			title:        normalizeCachedSearchText(item.Title),
			author:       normalizeCachedSearchText(item.Author),
			description:  normalizeCachedSearchText(item.Description),
			latest:       normalizeCachedSearchText(item.LatestChapter),
		}
	}
	return out
}

type catalogCache struct {
	mu        sync.Mutex
	file      os.FileInfo
	generated time.Time
	entries   []indexedResult
}

var searchCatalogs sync.Map
var cachedSearchVariantReplacer = strings.NewReplacer(
	"妳", "你",
	"祢", "你",
)

func cachedSearchResults(ctx context.Context, cacheDir, siteKey string, ttl time.Duration, disabled bool, build func(context.Context) ([]model.SearchResult, error)) ([]indexedResult, error) {
	if disabled {
		items, err := build(ctx)
		return indexResults(items), err
	}
	if ttl <= 0 {
		ttl = defaultSearchIndexTTL
	}
	path := filepath.Join(cacheDir, siteKey, "search_index.json")
	raw, _ := searchCatalogs.LoadOrStore(siteKey, &catalogCache{})
	c := raw.(*catalogCache)
	c.mu.Lock()
	defer c.mu.Unlock()
	info, err := os.Stat(path)
	if err == nil && c.file != nil && info.Size() == c.file.Size() &&
		info.ModTime().Equal(c.file.ModTime()) && os.SameFile(c.file, info) &&
		(c.generated.IsZero() || time.Since(c.generated) <= ttl) {
		return c.entries, nil
	}
	c.entries, c.file = nil, nil
	var saved cachedSearchIndex
	if err == nil {
		if data, readErr := os.ReadFile(path); readErr != nil || json.Unmarshal(data, &saved) != nil {
			saved = cachedSearchIndex{}
		}
	}
	if len(saved.Items) == 0 || (!saved.GeneratedAt.IsZero() && time.Since(saved.GeneratedAt) > ttl) {
		if err := ctx.Err(); err != nil && len(saved.Items) == 0 {
			return nil, err
		}
		if ctx.Err() == nil {
			items, err := build(ctx)
			if err == nil && len(items) > 0 {
				saved = cachedSearchIndex{time.Now().UTC(), items}
				if err := writeCachedSearchIndex(path, items); err != nil {
					return indexResults(items), nil
				}
				info, _ = os.Stat(path)
			} else if len(saved.Items) == 0 {
				return indexResults(items), err
			}
		}
	}
	entries := indexResults(saved.Items)
	// Avoid retaining very large catalogs on mobile after a search.
	if info != nil && info.Size() <= 8<<20 {
		c.entries, c.file, c.generated = entries, info, saved.GeneratedAt
	}
	return entries, nil
}

func writeCachedSearchIndex(path string, items []model.SearchResult) error {
	return fileutil.Replace(path, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(cachedSearchIndex{time.Now().UTC(), items})
	})
}

func searchCachedResults(items []indexedResult, keyword string, limit int) []model.SearchResult {
	keywordNorm := normalizeCachedSearchText(keyword)
	if keywordNorm == "" {
		return nil
	}

	type scoredResult struct {
		item  *model.SearchResult
		score int
	}

	var scored []scoredResult
	for i := range items {
		item := &items[i]
		score := cachedSearchScore(item, keywordNorm)
		if score <= 0 {
			continue
		}
		scored = append(scored, scoredResult{
			item:  &item.SearchResult,
			score: score,
		})
	}

	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		if len(scored[i].item.Description) != len(scored[j].item.Description) {
			return len(scored[i].item.Description) > len(scored[j].item.Description)
		}
		return scored[i].item.BookID < scored[j].item.BookID
	})

	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	results := make([]model.SearchResult, len(scored))
	for idx, item := range scored {
		results[idx] = *item.item
	}
	return results
}

func dedupeSearchResults(items []model.SearchResult) []model.SearchResult {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	deduped := make([]model.SearchResult, 0, len(items))
	for _, item := range items {
		key := item.Site + "|" + item.BookID
		if item.BookID == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		deduped = append(deduped, item)
	}
	return deduped
}

func cachedSearchScore(item *indexedResult, keyword string) int {
	title, author, description, latest := item.title, item.author, item.description, item.latest
	score := 0
	switch {
	case title == keyword:
		score += 1200
	case strings.HasPrefix(title, keyword):
		score += 950
	case strings.Contains(title, keyword):
		score += 820
	}
	switch {
	case author == keyword:
		score += 620
	case strings.HasPrefix(author, keyword):
		score += 500
	case strings.Contains(author, keyword):
		score += 360
	}
	if strings.Contains(description, keyword) {
		score += 220
	}
	if strings.Contains(latest, keyword) {
		score += 120
	}
	if score == 0 {
		return 0
	}
	if item.CoverURL != "" {
		score += 20
	}
	if item.Description != "" {
		score += 15
	}
	return score
}

func normalizeCachedSearchText(value string) string {
	value = cachedSearchVariantReplacer.Replace(value)
	value = strings.TrimSpace(textconv.ToSimplified(value))
	if value == "" {
		return ""
	}
	value = strings.ToLower(value)

	var builder strings.Builder
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.In(r, unicode.Han) {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}
