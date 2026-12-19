package app

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/site"
	"github.com/guohuiyuan/go-novel-dl/internal/textconv"
)

type HybridSearchOptions struct {
	Sites          []string      `json:"sites,omitempty"`
	OverallLimit   int           `json:"overall_limit,omitempty"`
	PerSiteLimit   int           `json:"per_site_limit,omitempty"`
	PerSiteTimeout time.Duration `json:"-"`
	Exact          bool          `json:"exact,omitempty"`
	Tag            string        `json:"tag,omitempty"`
}

// 聚合搜索达到配额后给慢渠道的宽限期：快渠道往往一次返回大量泛匹配，
// 会在精确匹配渠道（如刺猬猫）回来之前抢先填满结果。给一个短暂窗口收尾，
// 让这些渠道的高相关结果也能进入排序，避免目标书被泛匹配挤掉。
// 用 var 以便测试覆盖。
var hybridSearchGracePeriod = 2500 * time.Millisecond

type SearchWarning struct {
	Site  string `json:"site"`
	Error string `json:"error"`
}

type HybridSearchResult struct {
	Key           string               `json:"key"`
	Title         string               `json:"title"`
	Author        string               `json:"author"`
	Description   string               `json:"description,omitempty"`
	CoverURL      string               `json:"cover_url,omitempty"`
	LatestChapter string               `json:"latest_chapter,omitempty"`
	PreferredSite string               `json:"preferred_site"`
	Primary       model.SearchResult   `json:"primary"`
	Variants      []model.SearchResult `json:"variants"`
	SourceCount   int                  `json:"source_count"`
	Score         float64              `json:"score"`
	Relevance     float64              `json:"relevance"`
}

type HybridSearchResponse struct {
	Keyword   string               `json:"keyword"`
	Sites     []string             `json:"sites"`
	Results   []HybridSearchResult `json:"results"`
	Warnings  []SearchWarning      `json:"warnings,omitempty"`
	TagSearch bool                 `json:"tag_search,omitempty"`
}

type siteSearchResponse struct {
	siteKey   string
	items     []model.SearchResult
	err       error
	tagSearch bool
}

type hybridSearchGroup struct {
	key           string
	primary       model.SearchResult
	variants      []model.SearchResult
	bestScore     float64
	bestRelevance float64
}

func (r *Runtime) DefaultSearchSites() []string {
	if r == nil || r.Registry == nil {
		return nil
	}
	return r.Registry.DefaultSearchKeys()
}

func (r *Runtime) DefaultDownloadSites() []string {
	if r == nil || r.Registry == nil {
		return nil
	}
	return r.Registry.DefaultDownloadKeys()
}

func (r *Runtime) AllSearchSites() []string {
	if r == nil || r.Registry == nil {
		return nil
	}
	return r.Registry.SearchableKeys()
}

func (r *Runtime) AllDownloadSites() []string {
	if r == nil || r.Registry == nil {
		return nil
	}
	return r.Registry.DownloadableKeys()
}

func (r *Runtime) SiteDescriptors() []site.SiteDescriptor {
	if r == nil || r.Registry == nil {
		return nil
	}
	return r.Registry.AllSiteDescriptors()
}

func (r *Runtime) HybridSearch(ctx context.Context, keyword string, opts HybridSearchOptions) (HybridSearchResponse, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return HybridSearchResponse{}, fmt.Errorf("关键字不能为空")
	}
	if r == nil || r.Registry == nil || r.Config == nil {
		return HybridSearchResponse{}, fmt.Errorf("运行时尚未初始化")
	}

	sites := NormalizeSiteKeys(opts.Sites)
	if len(sites) == 0 {
		sites = r.Registry.DefaultSearchKeys()
	}
	if len(sites) == 0 {
		return HybridSearchResponse{}, fmt.Errorf("当前没有可搜索的渠道")
	}

	perSiteLimit := opts.PerSiteLimit
	if perSiteLimit <= 0 {
		perSiteLimit = 8
	}
	perSiteTimeout := opts.PerSiteTimeout

	searchCtx, cancelSearches := context.WithCancel(ctx)
	defer cancelSearches()

	siteResults := make(chan siteSearchResponse, len(sites))
	tagSearchUsed := false
	for _, siteKey := range sites {
		go func() {

			resolved := r.Config.ResolveSiteConfig(siteKey)
			client, err := r.Registry.Build(siteKey, resolved)
			if err != nil {
				siteResults <- siteSearchResponse{siteKey: siteKey, err: err}
				return
			}
			if !client.Capabilities().Search {
				siteResults <- siteSearchResponse{
					siteKey: siteKey,
					err:     fmt.Errorf("渠道 %s 不支持搜索", siteKey),
				}
				return
			}

			siteTimeout := perSiteTimeout
			if siteTimeout <= 0 {
				siteTimeout = defaultHybridSearchPerSiteTimeout(siteKey, len(sites) > 1)
			}
			siteCtx := searchCtx
			cancel := func() {}
			if siteTimeout > 0 {
				siteCtx, cancel = context.WithTimeout(searchCtx, siteTimeout)
			}
			defer cancel()

			var items []model.SearchResult
			usedTagSearch := false
			if tag := strings.TrimSpace(opts.Tag); tag != "" && len(sites) == 1 {
				if tagSearcher, ok := client.(site.TagSearcher); ok {
					items, err = tagSearcher.SearchTag(siteCtx, tag, perSiteLimit)
					usedTagSearch = err == nil
				}
				if !usedTagSearch {
					items, err = client.Search(siteCtx, keyword, perSiteLimit)
				}
			} else {
				items, err = client.Search(siteCtx, keyword, perSiteLimit)
			}
			if err != nil {
				siteResults <- siteSearchResponse{siteKey: siteKey, err: err}
				return
			}

			items = textconv.NormalizeSearchResultsLocale(items, resolved.General.LocaleStyle)
			if opts.Exact && !usedTagSearch {
				items = filterSearchResultsByKeyword(items, normalizeSearchKeywordLocale(keyword, resolved.General.LocaleStyle))
			}
			siteResults <- siteSearchResponse{siteKey: siteKey, items: items, tagSearch: usedTagSearch}
		}()
	}

	// Fold each source into the groups once. No allocations are sized by a
	// caller-provided result limit and the final ranking runs only once.
	groups := make(map[string]*hybridSearchGroup)
	siteRank := make(map[string]int)
	for i, key := range r.Registry.DefaultSearchKeys() {
		siteRank[key] = i
	}
	query := normalizeSearchText(keyword)
	warnings := make([]SearchWarning, 0)
	completed := 0
	// 收集到足够结果后，不再立刻取消其余渠道：先给一个宽限期，
	// 让响应稍慢但相关度更高的渠道（如刺猬猫）有机会把精确匹配补进来，
	// 避免快渠道（返回大量泛匹配）抢先填满配额导致目标书丢失。
	var graceCh <-chan time.Time
collect:
	for completed < len(sites) {
		select {
		case result := <-siteResults:
			completed++
			tagSearchUsed = tagSearchUsed || result.tagSearch
			if result.err != nil {
				warnings = append(warnings, SearchWarning{
					Site:  result.siteKey,
					Error: result.err.Error(),
				})
				continue
			}
			addSearchResults(groups, result.items, query, siteRank)
			if graceCh == nil && opts.OverallLimit > 0 && len(groups) >= opts.OverallLimit && completed < len(sites) {
				graceCh = time.After(hybridSearchGracePeriod)
			}
		case <-graceCh:
			break collect
		case <-ctx.Done():
			break collect
		}
	}
	cancelSearches()
	results := rankSearchResults(groups, siteRank, opts.OverallLimit)
	return newHybridSearchResponse(keyword, sites, results, warnings, tagSearchUsed), nil
}

func newHybridSearchResponse(keyword string, sites []string, results []HybridSearchResult, warnings []SearchWarning, tagSearch bool) HybridSearchResponse {
	sort.SliceStable(warnings, func(i, j int) bool {
		return warnings[i].Site < warnings[j].Site
	})
	return HybridSearchResponse{
		Keyword:   keyword,
		Sites:     sites,
		Results:   results,
		Warnings:  warnings,
		TagSearch: tagSearch,
	}
}

func defaultHybridSearchPerSiteTimeout(siteKey string, multiSite bool) time.Duration {
	if !multiSite {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(siteKey)) {
	case "aaatxt":
		return 90 * time.Second
	case "tianyabooks", "linovelib":
		return 3 * time.Minute
	case "esjzone":
		return 50 * time.Second
	case "biquge345":
		// 搜索被软限流，空结果要等满冷却窗口后重试，单渠道需要更长时间。
		return 40 * time.Second
	case "tongrenshe", "n8novel", "biquge5", "piaotia", "qbtr":
		return 45 * time.Second
	default:
		return 20 * time.Second
	}
}

func addSearchResults(groups map[string]*hybridSearchGroup, items []model.SearchResult, query string, siteRank map[string]int) {
	for _, item := range items {
		title, author := normalizeSearchText(item.Title), normalizeSearchText(item.Author)
		key := title
		if author != "" {
			key += "|" + author
		}
		if key == "" {
			key = item.Site + "|" + item.BookID
		}
		group := groups[key]
		if group == nil {
			group = &hybridSearchGroup{key: key}
			groups[key] = group
		}
		if hasVariant(group.variants, item) {
			continue
		}

		group.variants = append(group.variants, item)
		score, relevance := searchScores(item, query, title, author, siteRank)
		if relevance > group.bestRelevance {
			group.bestRelevance = relevance
		}
		if group.primary.BookID == "" || shouldPreferCandidate(item, score, group.primary, group.bestScore, siteRank) {
			group.primary = item
			group.bestScore = score
		}
	}
}

func rankSearchResults(groups map[string]*hybridSearchGroup, siteRank map[string]int, limit int) []HybridSearchResult {
	if len(groups) == 0 {
		return nil
	}
	results := make([]HybridSearchResult, 0, len(groups))
	for _, group := range groups {
		sort.SliceStable(group.variants, func(i, j int) bool {
			left := group.variants[i]
			right := group.variants[j]
			if sitePreferenceRank(left.Site, siteRank) != sitePreferenceRank(right.Site, siteRank) {
				return sitePreferenceRank(left.Site, siteRank) < sitePreferenceRank(right.Site, siteRank)
			}
			return left.BookID < right.BookID
		})

		primary := group.primary
		score := group.bestScore + float64(len(group.variants)-1)*0.05
		results = append(results, HybridSearchResult{
			Key:           group.key,
			Title:         firstNonEmpty(primary.Title, longestTitle(group.variants)),
			Author:        firstNonEmpty(primary.Author, longestAuthor(group.variants)),
			Description:   bestDescription(primary, group.variants),
			CoverURL:      bestCover(primary, group.variants),
			LatestChapter: bestLatestChapter(primary, group.variants),
			PreferredSite: primary.Site,
			Primary:       primary,
			Variants:      group.variants,
			SourceCount:   len(group.variants),
			Score:         score,
			Relevance:     group.bestRelevance,
		})
	}

	sort.SliceStable(results, func(i, j int) bool {
		// 关键字相关度优先：与搜索词匹配越紧密的书排在最前。
		if !relevanceEqual(results[i].Relevance, results[j].Relevance) {
			return results[i].Relevance > results[j].Relevance
		}
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		if results[i].SourceCount != results[j].SourceCount {
			return results[i].SourceCount > results[j].SourceCount
		}
		if sitePreferenceRank(results[i].PreferredSite, siteRank) != sitePreferenceRank(results[j].PreferredSite, siteRank) {
			return sitePreferenceRank(results[i].PreferredSite, siteRank) < sitePreferenceRank(results[j].PreferredSite, siteRank)
		}
		if results[i].Title != results[j].Title {
			return results[i].Title < results[j].Title
		}
		return results[i].Primary.BookID < results[j].Primary.BookID
	})

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results
}

// NormalizeSiteKeys trims and deduplicates site keys in request order.
func NormalizeSiteKeys(items []string) []string {
	if len(items) == 0 {
		return nil
	}

	seen := make(map[string]struct{}, len(items))
	keys := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		keys = append(keys, item)
	}
	return keys
}

func hasVariant(items []model.SearchResult, candidate model.SearchResult) bool {
	for _, item := range items {
		if item.Site == candidate.Site && item.BookID == candidate.BookID {
			return true
		}
	}
	return false
}

func shouldPreferCandidate(candidate model.SearchResult, candidateScore float64, current model.SearchResult, currentScore float64, siteRank map[string]int) bool {
	if candidateScore != currentScore {
		return candidateScore > currentScore
	}
	if sitePreferenceRank(candidate.Site, siteRank) != sitePreferenceRank(current.Site, siteRank) {
		return sitePreferenceRank(candidate.Site, siteRank) < sitePreferenceRank(current.Site, siteRank)
	}
	if len(candidate.Description) != len(current.Description) {
		return len(candidate.Description) > len(current.Description)
	}
	if (candidate.CoverURL != "") != (current.CoverURL != "") {
		return candidate.CoverURL != ""
	}
	return candidate.BookID < current.BookID
}

func searchScores(item model.SearchResult, query, title, author string, siteRank map[string]int) (float64, float64) {
	titleMatch, authorMatch := similarityScore(query, title), similarityScore(query, author)
	score := titleMatch*0.8 + authorMatch*0.15
	if author != "" && strings.Contains(query, author) {
		score += 0.1
	}
	if item.Description != "" {
		score += 0.03
	}
	if item.CoverURL != "" {
		score += 0.03
	}
	if item.LatestChapter != "" {
		score += 0.02
	}
	score += preferredSiteBonus(item.Site, siteRank)
	// Relevance excludes site preferences and rewards full substrings.
	relevance := max(titleMatch, authorMatch*0.6)
	if query != "" && strings.Contains(title, query) {
		coverage := float64(utf8.RuneCountInString(query)) / float64(utf8.RuneCountInString(title))
		relevance = max(relevance, 0.9+coverage*0.1)
	}
	return score, relevance
}

func relevanceEqual(a, b float64) bool {
	const epsilon = 1e-9
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	return diff < epsilon
}

func preferredSiteBonus(siteKey string, siteRank map[string]int) float64 {
	rank := sitePreferenceRank(siteKey, siteRank)
	if rank >= 1000 {
		return 0
	}
	return 0.12 - float64(rank)*0.005
}

func sitePreferenceRank(siteKey string, siteRank map[string]int) int {
	rank, ok := siteRank[siteKey]
	if ok {
		return rank
	}
	return 1000
}

func normalizeSearchText(value string) string {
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

func filterSearchResultsByKeyword(items []model.SearchResult, keyword string) []model.SearchResult {
	keywordNorm := normalizeSearchText(keyword)
	if keywordNorm == "" || len(items) == 0 {
		return items
	}
	filtered := make([]model.SearchResult, 0, len(items))
	for _, item := range items {
		if searchResultContainsKeyword(item, keywordNorm) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func searchResultContainsKeyword(item model.SearchResult, keywordNorm string) bool {
	for _, value := range []string{item.Title, item.Author, item.Description, item.LatestChapter} {
		if strings.Contains(normalizeSearchText(value), keywordNorm) {
			return true
		}
	}
	return false
}

func normalizeSearchKeywordLocale(keyword, localeStyle string) string {
	style := strings.ToLower(strings.TrimSpace(localeStyle))
	switch style {
	case "simplified", "zh_cn", "zh-cn", "zh-hans":
		return textconv.ToSimplified(keyword)
	default:
		return keyword
	}
}

func similarityScore(a, b string) float64 {
	switch {
	case a == "" || b == "":
		return 0
	case a == b:
		return 1
	case strings.Contains(a, b) || strings.Contains(b, a):
		x, y := utf8.RuneCountInString(a), utf8.RuneCountInString(b)
		return 0.75 + float64(min(x, y))/float64(max(x, y))*0.2
	}
	left, right := []rune(a), []rune(b)
	if len(left) < len(right) {
		left, right = right, left
	}
	// Store one row on the shorter axis. diagonal holds the previous
	// row's value before it is overwritten.
	row := make([]int, len(right)+1)
	for j := range row {
		row[j] = j
	}
	for i, x := range left {
		diagonal := row[0]
		row[0] = i + 1
		for j, y := range right {
			cost := diagonal
			if x != y {
				cost++
			}
			diagonal, row[j+1] = row[j+1], min(row[j]+1, row[j+1]+1, cost)
		}
	}
	return 1 - float64(row[len(right)])/float64(len(left))
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func longestTitle(items []model.SearchResult) string {
	best := ""
	for _, item := range items {
		if len(item.Title) > len(best) {
			best = item.Title
		}
	}
	return best
}

func longestAuthor(items []model.SearchResult) string {
	best := ""
	for _, item := range items {
		if len(item.Author) > len(best) {
			best = item.Author
		}
	}
	return best
}

func bestDescription(primary model.SearchResult, items []model.SearchResult) string {
	best := primary.Description
	for _, item := range items {
		if len(item.Description) > len(best) {
			best = item.Description
		}
	}
	return best
}

func bestCover(primary model.SearchResult, items []model.SearchResult) string {
	if primary.CoverURL != "" {
		return primary.CoverURL
	}
	for _, item := range items {
		if item.CoverURL != "" {
			return item.CoverURL
		}
	}
	return ""
}

func bestLatestChapter(primary model.SearchResult, items []model.SearchResult) string {
	if primary.LatestChapter != "" {
		return primary.LatestChapter
	}
	for _, item := range items {
		if item.LatestChapter != "" {
			return item.LatestChapter
		}
	}
	return ""
}
