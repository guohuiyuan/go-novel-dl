package site

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
	charsetpkg "golang.org/x/net/html/charset"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

var (
	ixdzsBookRe      = regexp.MustCompile(`^/read/(\d+)/?$`)
	ixdzsChapterRe   = regexp.MustCompile(`^/read/(\d+)/(p\d+)\.html$`)
	ixdzsTokenRegexp = regexp.MustCompile(`(?i)(?:let|var|const)\s+token\s*=\s*["']([^"']+)["']`)
	ixdzsShellIPRe   = regexp.MustCompile(`__cn_v=([\d.]+)`)
	ixdzsShellNumRe  = regexp.MustCompile(`\((\d+)\)\.toString\(36\)\+\((\d+)\)\.toString\(36\)`)
)

const ixdzs8VisitorCookie = "__cn_v=ix26_k7m9p3w8"

type Ixdzs8Site struct {
	cfg           config.ResolvedSiteConfig
	html          HTMLSite
	client        *http.Client
	baseURL       string
	catalogURL    string
	searchURL     string
	visitorCookie string
}

func NewIxdzs8Site(cfg config.ResolvedSiteConfig) *Ixdzs8Site {
	timeout := 15 * time.Second
	if cfg.General.Timeout > 0 {
		timeout = time.Duration(cfg.General.Timeout * float64(time.Second))
	}
	jar, _ := cookiejar.New(nil)
	client := newSiteHTTPClient(timeout, siteHTTPClientOptions{Jar: jar})
	baseURL := "https://ixdzs8.com"
	return &Ixdzs8Site{
		cfg:        cfg,
		html:       NewHTMLSite(client),
		client:     client,
		baseURL:    baseURL,
		catalogURL: baseURL + "/novel/html",
		searchURL:  baseURL + "/bsearch",
	}
}

func (s *Ixdzs8Site) Key() string         { return "ixdzs8" }
func (s *Ixdzs8Site) DisplayName() string { return "Ixdzs8" }
func (s *Ixdzs8Site) Capabilities() Capabilities {
	return Capabilities{Download: true, Search: true, Login: false}
}

func (s *Ixdzs8Site) ResolveURL(rawURL string) (*ResolvedURL, bool) {
	parsed, err := normalizeURL(rawURL)
	if err != nil {
		return nil, false
	}
	host := strings.ToLower(strings.TrimPrefix(parsed.Host, "www."))
	if host != "ixdzs8.com" {
		return nil, false
	}
	if m := ixdzsChapterRe.FindStringSubmatch(parsed.Path); len(m) == 3 {
		return &ResolvedURL{SiteKey: s.Key(), BookID: m[1], ChapterID: m[2], Canonical: "https://ixdzs8.com" + parsed.Path}, true
	}
	if m := ixdzsBookRe.FindStringSubmatch(parsed.Path); len(m) == 2 {
		return &ResolvedURL{SiteKey: s.Key(), BookID: m[1], Canonical: "https://ixdzs8.com" + parsed.Path}, true
	}
	return nil, false
}

func (s *Ixdzs8Site) Download(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	book, err := s.DownloadPlan(ctx, ref)
	if err != nil {
		return nil, err
	}
	for i, ch := range book.Chapters {
		loaded, err := s.FetchChapter(ctx, ref.BookID, ch)
		if err != nil {
			return nil, err
		}
		loaded.Order = i + 1
		book.Chapters[i] = loaded
	}
	return book, nil
}

func (s *Ixdzs8Site) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	infoMarkup, err := s.fetchVerifiedHTML(ctx, s.bookInfoURL(ref.BookID))
	if err != nil {
		return nil, err
	}
	catalogMarkup, err := s.postCatalog(ctx, ref.BookID)
	if err != nil {
		return nil, err
	}
	infoDoc, err := parseHTML(infoMarkup)
	if err != nil {
		return nil, err
	}
	book := &model.Book{
		Site: s.Key(),
		ID:   ref.BookID,
		Title: fallback(metaProperty(infoDoc, "og:novel:book_name"), cleanText(nodeText(findFirst(infoDoc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "h1" && hasAncestorClass(n, "n-text")
		})))),
		Author:      fallback(metaProperty(infoDoc, "og:novel:author"), cleanText(nodeText(findFirst(infoDoc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "a" && hasClass(n, "bauthor") })))),
		Description: cleanIxdzsSummary(metaProperty(infoDoc, "og:description")),
		SourceURL:   s.bookInfoURL(ref.BookID),
		CoverURL: fallback(metaProperty(infoDoc, "og:image"), attrValue(findFirst(infoDoc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "img" && hasAncestorClass(n, "n-img")
		}), "src")),
		Tags:         extractCommonBookTags(infoDoc),
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	chapters, err := parseIxdzsCatalog(catalogMarkup, ref.BookID, s.baseURL)
	if err != nil {
		return nil, err
	}
	book.Chapters = applyChapterRange(chapters, ref)
	return book, nil
}

func parseIxdzsCatalog(markup, bookID, baseURL string) ([]model.Chapter, error) {
	doc, err := parseHTML(markup)
	if err != nil {
		return nil, err
	}

	bookID = strings.TrimSpace(bookID)
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	chapters := make([]model.Chapter, 0)
	seen := make(map[string]struct{})
	for _, item := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "li" && !hasClass(n, "catalog-all")
	}) {
		link := findFirst(item, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "a"
		})
		chapterID := ixdzsCatalogChapterID(attrValue(link, "href"), bookID)
		if chapterID == "" {
			continue
		}
		if _, exists := seen[chapterID]; exists {
			continue
		}
		seen[chapterID] = struct{}{}
		title := compactWhitespace(nodeText(link))
		if title == "" {
			title = compactWhitespace(nodeText(item))
		}
		chapters = append(chapters, model.Chapter{
			ID:    chapterID,
			Title: title,
			URL:   baseURL + "/read/" + bookID + "/" + chapterID + ".html",
			Order: len(chapters) + 1,
		})
	}
	if len(chapters) == 0 {
		return nil, fmt.Errorf("ixdzs8 catalog chapters not found")
	}
	return chapters, nil
}

func ixdzsCatalogChapterID(rawHref, bookID string) string {
	rawHref = strings.TrimSpace(rawHref)
	if rawHref == "" {
		return ""
	}
	parsed, err := url.Parse(rawHref)
	if err != nil {
		return ""
	}
	if host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www."); host != "" && host != "ixdzs8.com" {
		return ""
	}
	match := ixdzsChapterRe.FindStringSubmatch(parsed.Path)
	if len(match) != 3 || strings.TrimSpace(bookID) == "" || match[1] != strings.TrimSpace(bookID) {
		return ""
	}
	return match[2]
}

func (s *Ixdzs8Site) FetchChapter(ctx context.Context, bookID string, chapter model.Chapter) (model.Chapter, error) {
	chapterURL := s.chapterURL(bookID, chapter.ID)
	markup, err := s.fetchVerifiedHTML(ctx, chapterURL)
	if err != nil {
		return chapter, err
	}
	if strings.Contains(markup, "og:novel:book_name") && !strings.Contains(markup, "page-content") {
		return chapter, fmt.Errorf("ixdzs8 redirected to book landing page instead of chapter page")
	}
	doc, err := parseHTML(markup)
	if err != nil {
		return chapter, err
	}
	if title := cleanText(nodeText(findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "h1" && hasAncestorClass(n, "page-d-top")
	}))); title != "" {
		chapter.Title = title
	}
	if chapter.Title == "" {
		chapter.Title = cleanText(nodeText(findFirst(doc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "h3" && hasAncestorClass(n, "page-content")
		})))
	}
	paragraphs := make([]string, 0)
	for _, p := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "p" && hasAncestorTag(n, "section") && hasAncestorClass(n, "page-content")
	}) {
		if strings.Contains(attrValue(p, "class"), "abg") {
			continue
		}
		text := compactWhitespace(nodeText(p))
		if text == "" || isIxdzsAd(text) {
			continue
		}
		paragraphs = append(paragraphs, text)
	}
	if len(paragraphs) == 0 {
		if contentNode := findFirst(doc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "page-content")
		}); contentNode != nil {
			for _, line := range strings.Split(cleanText(nodeTextPreserveLineBreaks(contentNode)), "\n") {
				line = compactWhitespace(line)
				if line == "" || isIxdzsAd(line) {
					continue
				}
				paragraphs = append(paragraphs, line)
			}
		}
	}
	if len(paragraphs) == 0 {
		for _, p := range findAll(doc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "p"
		}) {
			text := compactWhitespace(nodeText(p))
			if text == "" || isIxdzsAd(text) {
				continue
			}
			paragraphs = append(paragraphs, text)
		}
	}
	if len(paragraphs) > 0 {
		first := strings.ReplaceAll(paragraphs[0], chapter.Title, "")
		first = strings.ReplaceAll(first, strings.ReplaceAll(chapter.Title, " ", ""), "")
		first = strings.TrimSpace(first)
		if first == "" {
			paragraphs = paragraphs[1:]
		} else {
			paragraphs[0] = first
		}
	}
	if len(paragraphs) > 0 && strings.Contains(paragraphs[len(paragraphs)-1], "本章完") {
		paragraphs = paragraphs[:len(paragraphs)-1]
	}
	if len(paragraphs) == 0 {
		return chapter, fmt.Errorf("ixdzs8 chapter content not found")
	}
	chapter.Content = strings.Join(paragraphs, "\n")
	chapter.Downloaded = true
	return chapter, nil
}

func (s *Ixdzs8Site) Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}

	markup, err := s.fetchVerifiedHTML(ctx, s.searchURL+"?q="+url.QueryEscape(keyword))
	if err != nil {
		return nil, err
	}
	results, err := parseIxdzsSearchResults(markup)
	if err != nil {
		return nil, err
	}
	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

func parseIxdzsSearchResults(markup string) ([]model.SearchResult, error) {
	doc, err := parseHTML(markup)
	if err != nil {
		return nil, err
	}

	results := make([]model.SearchResult, 0)
	seen := map[string]struct{}{}
	for _, item := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "li" && hasClass(n, "burl")
	}) {
		titleLink := findFirst(item, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "a" && hasAncestorClass(n, "bname")
		})
		bookID := ixdzsSearchBookID(attrValue(titleLink, "href"))
		if bookID == "" {
			bookID = ixdzsSearchBookID(attrValue(item, "data-url"))
		}
		if bookID == "" {
			continue
		}
		if _, exists := seen[bookID]; exists {
			continue
		}
		seen[bookID] = struct{}{}

		description := cleanIxdzsSummary(cleanText(nodeText(findFirst(item, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "p" && hasClass(n, "l-p2")
		}))))

		results = append(results, model.SearchResult{
			Site:   "ixdzs8",
			BookID: bookID,
			Title:  cleanText(nodeText(titleLink)),
			Author: cleanText(nodeText(findFirst(item, func(n *html.Node) bool {
				return n.Type == html.ElementNode && n.Data == "a" && hasAncestorClass(n, "bauthor")
			}))),
			Description: description,
			URL:         fmt.Sprintf("https://ixdzs8.com/read/%s/", bookID),
			LatestChapter: cleanText(nodeText(findFirst(item, func(n *html.Node) bool {
				return n.Type == html.ElementNode && n.Data == "span" && hasClass(n, "l-chapter")
			}))),
			CoverURL: attrValue(findFirst(item, func(n *html.Node) bool {
				return n.Type == html.ElementNode && n.Data == "img"
			}), "src"),
		})
	}
	return results, nil
}

func ixdzsSearchBookID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		parsed, err := normalizeURL(raw)
		if err == nil {
			raw = parsed.Path
		}
	}
	match := ixdzsBookRe.FindStringSubmatch(raw)
	if len(match) != 2 {
		return ""
	}
	return match[1]
}

func (s *Ixdzs8Site) fetchVerifiedHTML(ctx context.Context, rawURL string) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		markup, err := s.html.GetWithHeaders(ctx, rawURL, s.requestHeaders())
		if err != nil {
			return "", err
		}
		// The site serves a JS shell that sets the __cn_v visitor cookie
		// client-side, then reloads. Replicate the cookie and re-fetch so we
		// get full content and subsequent POSTs pass the WAF.
		if cookie := ixdzs8VisitorCookieFromShell(markup); cookie != "" {
			s.visitorCookie = cookie
			markup, err = s.html.GetWithHeaders(ctx, rawURL, s.requestHeaders())
			if err != nil {
				return "", err
			}
		}
		if !isIxdzsChallengeMarkup(markup) {
			return markup, nil
		}
		if err := s.completeIxdzsChallenge(ctx, rawURL, markup); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("ixdzs8 challenge not bypassed")
}

func (s *Ixdzs8Site) postCatalog(ctx context.Context, bookID string) (string, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		payload, err := s.postCatalogOnce(ctx, bookID)
		if err != nil {
			lastErr = err
			if !strings.Contains(strings.ToLower(err.Error()), "http 403") || attempt == 2 {
				return "", err
			}
			if _, refreshErr := s.fetchVerifiedHTML(ctx, s.bookInfoURL(bookID)); refreshErr != nil {
				return "", fmt.Errorf("%w; ixdzs8 visitor session refresh failed: %v", err, refreshErr)
			}
			if sleepErr := sleepWithContext(ctx, 200*time.Millisecond); sleepErr != nil {
				return "", sleepErr
			}
			continue
		}
		if !isIxdzsChallengeMarkup(payload) {
			return payload, nil
		}
		if err := s.completeIxdzsChallenge(ctx, s.catalogURL, payload); err != nil {
			return "", err
		}
	}
	if lastErr != nil {
		return "", lastErr
	}
	return "", fmt.Errorf("ixdzs8 catalog challenge not bypassed")
}

func (s *Ixdzs8Site) bookInfoURL(bookID string) string {
	return strings.TrimRight(s.baseURL, "/") + "/read/" + strings.TrimSpace(bookID) + "/"
}

func (s *Ixdzs8Site) chapterURL(bookID, chapterID string) string {
	return strings.TrimRight(s.baseURL, "/") + "/read/" + strings.TrimSpace(bookID) + "/" + strings.TrimSpace(chapterID) + ".html"
}

func cleanIxdzsSummary(s string) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "&nbsp;", "")
	s = strings.ReplaceAll(s, "<br />", "\n")
	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = compactWhitespace(lines[i])
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func isIxdzsAd(text string) bool {
	return strings.TrimSpace(text) == "" || strings.Contains(text, "ixdzs")
}

func isIxdzsChallengeMarkup(markup string) bool {
	if !ixdzsTokenRegexp.MatchString(markup) {
		return false
	}
	return strings.Contains(markup, "challenge=") ||
		strings.Contains(markup, "正在进行安全验证") ||
		strings.Contains(markup, "正在進行安全驗證") ||
		strings.Contains(markup, "请稍等") ||
		strings.Contains(markup, "請稍等")
}

func (s *Ixdzs8Site) completeIxdzsChallenge(ctx context.Context, rawURL, markup string) error {
	m := ixdzsTokenRegexp.FindStringSubmatch(markup)
	if len(m) != 2 {
		return fmt.Errorf("ixdzs8 challenge token not found")
	}
	challengeURL, err := url.Parse(rawURL)
	if err != nil {
		return err
	}
	query := challengeURL.Query()
	query.Set("challenge", m[1])
	challengeURL.RawQuery = query.Encode()
	headers := s.requestHeaders()
	headers["Referer"] = rawURL
	if _, err := s.html.GetWithHeaders(ctx, challengeURL.String(), headers); err != nil {
		return err
	}
	return nil
}

func (s *Ixdzs8Site) postCatalogOnce(ctx context.Context, bookID string) (string, error) {
	form := url.Values{}
	form.Set("bid", bookID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.catalogURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("User-Agent", defaultBrowserUserAgent)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Origin", strings.TrimRight(s.baseURL, "/"))
	req.Header.Set("Referer", s.bookInfoURL(bookID))
	// Carry the __cn_v visitor cookie (computed from the JS shell) so the WAF
	// accepts the catalog POST; combine with any user-configured cookie.
	if cookie := s.cookieHeader(); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("ixdzs8 catalog http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	reader, err := charsetpkg.NewReader(bytes.NewReader(data), resp.Header.Get("Content-Type"))
	if err == nil {
		if decoded, decodeErr := io.ReadAll(reader); decodeErr == nil {
			return string(decoded), nil
		}
	}
	return string(data), nil
}

func (s *Ixdzs8Site) requestHeaders() map[string]string {
	headers := map[string]string{}
	if cookie := s.cookieHeader(); cookie != "" {
		headers["Cookie"] = cookie
	}
	return headers
}

func (s *Ixdzs8Site) cookieHeader() string {
	configured := strings.TrimSpace(s.cfg.Cookie)
	if len(configured) >= len("Cookie:") && strings.EqualFold(configured[:len("Cookie:")], "Cookie:") {
		configured = strings.TrimSpace(configured[len("Cookie:"):])
	}
	visitor := s.visitorCookie
	if visitor == "" {
		visitor = ixdzs8VisitorCookie
	}
	if ixdzs8CookieHasName(configured, "__cn_v") {
		return configured
	}
	if configured == "" {
		return visitor
	}
	return configured + "; " + visitor
}

// ixdzs8VisitorCookieFromShell replicates the cookie the site's JS shell sets
// client-side: __cn_v=<clientIP>_<base36(n1)><base36(n2)>.
func ixdzs8VisitorCookieFromShell(markup string) string {
	ipMatch := ixdzsShellIPRe.FindStringSubmatch(markup)
	numMatch := ixdzsShellNumRe.FindStringSubmatch(markup)
	if ipMatch == nil || numMatch == nil {
		return ""
	}
	n1, err1 := strconv.Atoi(numMatch[1])
	n2, err2 := strconv.Atoi(numMatch[2])
	if err1 != nil || err2 != nil {
		return ""
	}
	return "__cn_v=" + ipMatch[1] + "_" + ixdzs8Base36(n1) + ixdzs8Base36(n2)
}

func ixdzs8Base36(n int) string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{digits[n%36]}, b...)
		n /= 36
	}
	return string(b)
}

func ixdzs8CookieHasName(raw, name string) bool {
	for _, item := range strings.Split(raw, ";") {
		cookieName, _, ok := strings.Cut(strings.TrimSpace(item), "=")
		if ok && strings.TrimSpace(cookieName) == name {
			return true
		}
	}
	return false
}
