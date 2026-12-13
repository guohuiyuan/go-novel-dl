package site

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/png"
	"io"
	"mime"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

var (
	ciweimaoBookRe                = regexp.MustCompile(`^/book/(\d+)/?$`)
	ciweimaoChapterRe             = regexp.MustCompile(`^/chapter/(\d+)/?$`)
	ciweimaoChapterWithBookRe     = regexp.MustCompile(`^/chapter/(\d+)/(\d+)/?$`)
	ciweimaoChapterBookIDScriptRe = regexp.MustCompile(`(?s)HB\.book\s*=\s*\{[^}]*\bbook_id\s*:\s*(\d+)`)
	ciweimaoBookHrefRe            = regexp.MustCompile(`/book/(\d+)`)
	ciweimaoTitleCleanRe          = regexp.MustCompile(`\s+`)
	ciweimaoBaseURL               = "https://www.ciweimao.com"
	ciweimaoWapBaseURL            = "https://wap.ciweimao.com"
	ciweimaoChapterListURL        = ciweimaoBaseURL + "/chapter/get_chapter_list_in_chapter_detail"
	ciweimaoSessionURL            = ciweimaoBaseURL + "/chapter/ajax_get_session_code"
	ciweimaoDetailURL             = ciweimaoBaseURL + "/chapter/get_book_chapter_detail_info"
	ciweimaoImageSessionURL       = ciweimaoBaseURL + "/chapter/ajax_get_image_session_code"
	ciweimaoVIPImageURL           = ciweimaoBaseURL + "/chapter/book_chapter_image"
)

type CiweimaoSite struct {
	cfg           config.ResolvedSiteConfig
	html          HTMLSite
	client        *http.Client
	textChapterMu sync.Mutex
}

func NewCiweimaoSite(cfg config.ResolvedSiteConfig) *CiweimaoSite {
	timeout := 15 * time.Second
	if cfg.General.Timeout > 0 {
		timeout = time.Duration(cfg.General.Timeout * float64(time.Second))
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Timeout: timeout, Jar: jar}
	site := &CiweimaoSite{cfg: cfg, html: NewHTMLSite(client), client: client}
	site.injectCookieString(cfg.Cookie)
	return site
}

func (s *CiweimaoSite) injectCookieString(raw string) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= len("Cookie:") && strings.EqualFold(raw[:len("Cookie:")], "Cookie:") {
		raw = strings.TrimSpace(raw[len("Cookie:"):])
	}
	if raw == "" || s.client == nil || s.client.Jar == nil {
		return
	}
	cookies := make([]*http.Cookie, 0)
	for _, part := range strings.Split(raw, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		value = strings.TrimSpace(value)
		if name == "" {
			continue
		}
		cookies = append(cookies, &http.Cookie{Name: name, Value: value, Path: "/", Domain: ".ciweimao.com"})
	}
	if len(cookies) == 0 {
		return
	}
	for _, rawURL := range []string{ciweimaoBaseURL + "/", ciweimaoWapBaseURL + "/"} {
		u, err := url.Parse(rawURL)
		if err != nil {
			continue
		}
		s.client.Jar.SetCookies(u, cookies)
	}
}

func (s *CiweimaoSite) Key() string         { return "ciweimao" }
func (s *CiweimaoSite) DisplayName() string { return "Ciweimao" }
func (s *CiweimaoSite) Capabilities() Capabilities {
	return Capabilities{Download: true, Search: true, Login: false}
}

func (s *CiweimaoSite) ResolveURL(rawURL string) (*ResolvedURL, bool) {
	parsed, err := normalizeURL(rawURL)
	if err != nil {
		return nil, false
	}
	if !isCiweimaoHost(parsed.Hostname()) {
		return nil, false
	}
	if m := ciweimaoChapterWithBookRe.FindStringSubmatch(parsed.Path); len(m) == 3 {
		return &ResolvedURL{SiteKey: s.Key(), BookID: m[1], ChapterID: m[2], Canonical: "https://www.ciweimao.com/chapter/" + m[2]}, true
	}
	if m := ciweimaoBookRe.FindStringSubmatch(parsed.Path); len(m) == 2 {
		return &ResolvedURL{SiteKey: s.Key(), BookID: m[1], Canonical: "https://www.ciweimao.com" + parsed.Path}, true
	}
	if m := ciweimaoChapterRe.FindStringSubmatch(parsed.Path); len(m) == 2 {
		canonical := "https://www.ciweimao.com" + parsed.Path
		bookID := s.resolveCiweimaoChapterBookID(m[1], canonical)
		if bookID == "" {
			return nil, false
		}
		return &ResolvedURL{SiteKey: s.Key(), BookID: bookID, ChapterID: m[1], Canonical: canonical}, true
	}
	return nil, false
}

func (s *CiweimaoSite) Download(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	book, err := s.DownloadPlan(ctx, ref)
	if err != nil {
		return nil, err
	}
	for idx, chapter := range book.Chapters {
		loaded, err := s.FetchChapter(ctx, ref.BookID, chapter)
		if err != nil {
			return nil, err
		}
		loaded.Order = idx + 1
		book.Chapters[idx] = loaded
	}
	return book, nil
}

func (s *CiweimaoSite) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	bookURL := ciweimaoURL("/book/" + ref.BookID)
	markup, err := s.html.Get(ctx, bookURL)
	if err != nil {
		return nil, err
	}
	listMarkup, err := s.fetchCiweimaoChapterList(ctx, ref.BookID)
	if err != nil {
		return nil, err
	}
	infoDoc, err := parseHTML(markup)
	if err != nil {
		return nil, err
	}
	listDoc, err := parseHTML(listMarkup)
	if err != nil {
		return nil, err
	}
	book := &model.Book{
		Site:  s.Key(),
		ID:    ref.BookID,
		Title: fallback(metaProperty(infoDoc, "og:novel:book_name"), cleanText(nodeText(findFirst(infoDoc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "h1" && hasClass(n, "title") })))),
		Author: fallback(metaProperty(infoDoc, "og:novel:author"), cleanText(nodeText(findFirst(infoDoc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "a" && hasAncestorTag(n, "span") && hasAncestorTag(n.Parent.Parent, "h1")
		})))),
		Description: fallback(metaProperty(infoDoc, "og:description"), cleanText(nodeText(findFirst(infoDoc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "book-desc")
		})))),
		SourceURL: bookURL,
		CoverURL: fallback(metaProperty(infoDoc, "og:image"), attrValue(findFirst(infoDoc, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "img" && hasAncestorClass(n, "cover")
		}), "src")),
		Tags:         extractCommonBookTags(infoDoc),
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
	}
	if strings.TrimSpace(book.Description) == "" && strings.TrimSpace(book.Title) != "" {
		if results, err := s.Search(ctx, book.Title, 10); err == nil {
			fillCiweimaoBookFromSearch(book, results)
		}
	}
	chapters := parseCiweimaoChapters(listDoc, ciweimaoBaseURL, true)
	if len(chapters) == 0 {
		if wapMarkup, err := s.html.Get(ctx, ciweimaoWapURL("/book/"+ref.BookID)); err == nil {
			if wapDoc, err := parseHTML(wapMarkup); err == nil {
				chapters = parseCiweimaoChapters(wapDoc, ciweimaoWapBaseURL, true)
			}
		}
	}
	book.Chapters = applyChapterRange(chapters, ref)
	return book, nil
}

func fillCiweimaoBookFromSearch(book *model.Book, results []model.SearchResult) {
	if book == nil || len(results) == 0 {
		return
	}

	match := ciweimaoSearchFallbackMatch(book, results)
	if match == nil {
		return
	}

	if strings.TrimSpace(book.Title) == "" {
		book.Title = match.Title
	}
	if strings.TrimSpace(book.Author) == "" {
		book.Author = match.Author
	}
	if strings.TrimSpace(book.Description) == "" {
		book.Description = match.Description
	}
	if strings.TrimSpace(book.CoverURL) == "" {
		book.CoverURL = match.CoverURL
	}
	if strings.TrimSpace(book.SourceURL) == "" {
		book.SourceURL = match.URL
	}
}

func ciweimaoSearchFallbackMatch(book *model.Book, results []model.SearchResult) *model.SearchResult {
	if book == nil {
		return nil
	}

	for idx := range results {
		item := &results[idx]
		if item.Site == "ciweimao" && strings.TrimSpace(item.BookID) == strings.TrimSpace(book.ID) {
			return item
		}
	}

	bookTitle := normalizeCiweimaoFallbackText(book.Title)
	bookAuthor := normalizeCiweimaoFallbackText(book.Author)
	for idx := range results {
		item := &results[idx]
		if item.Site != "ciweimao" {
			continue
		}
		if bookTitle != "" && normalizeCiweimaoFallbackText(item.Title) != bookTitle {
			continue
		}
		if bookAuthor != "" && normalizeCiweimaoFallbackText(item.Author) != bookAuthor {
			continue
		}
		return item
	}
	return nil
}

func normalizeCiweimaoFallbackText(value string) string {
	return ciweimaoTitleCleanRe.ReplaceAllString(strings.TrimSpace(value), "")
}

func (s *CiweimaoSite) FetchChapter(ctx context.Context, bookID string, chapter model.Chapter) (model.Chapter, error) {
	_ = bookID
	chapterURL := ciweimaoURL("/chapter/" + chapter.ID)
	markup, err := s.html.Get(ctx, chapterURL)
	if err != nil {
		return chapter, err
	}
	if title := extractCiweimaoTitle(markup); title != "" {
		chapter.Title = title
	}
	if strings.Contains(markup, "J_ImgRead") || strings.Contains(markup, "J_BookImage") {
		return s.fetchCiweimaoImageChapter(ctx, chapter, chapterURL)
	}
	s.textChapterMu.Lock()
	defer s.textChapterMu.Unlock()
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		loaded, err := s.fetchCiweimaoTextChapter(ctx, chapter)
		if err == nil {
			return loaded, nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return chapter, ctx.Err()
		case <-time.After(time.Duration(180*(attempt+1)) * time.Millisecond):
		}
	}
	return chapter, lastErr
}

func (s *CiweimaoSite) fetchCiweimaoTextChapter(ctx context.Context, chapter model.Chapter) (model.Chapter, error) {
	chapterURL := ciweimaoURL("/chapter/" + chapter.ID)
	session, err := s.fetchCiweimaoSession(ctx, chapter.ID)
	if err != nil {
		return chapter, err
	}
	detail, err := s.fetchCiweimaoDetail(ctx, chapter.ID, session.ChapterAccessKey)
	if err != nil {
		return chapter, err
	}
	plain, err := decryptCiweimao(detail.ChapterContent, detail.EncryptKeys, session.ChapterAccessKey)
	if err != nil {
		return chapter, err
	}
	doc, err := parseHTML(plain)
	if err != nil {
		return chapter, err
	}
	for _, span := range findAll(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "span" }) {
		removeNode(span)
	}
	expandCiweimaoContentImages(ctx, s, doc, chapterURL)
	paragraphs := cleanContentParagraphs(findAll(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "p" }), nil)
	if len(paragraphs) == 0 {
		return chapter, fmt.Errorf("ciweimao chapter content not found")
	}
	chapter.Content = strings.Join(paragraphs, "\n")
	chapter.Downloaded = true
	return chapter, nil
}

func (s *CiweimaoSite) Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 30
	}

	results := make([]model.SearchResult, 0, limit)
	for page := 1; len(results) < limit; page++ {
		pageResults, hasNext, err := s.searchPage(ctx, keyword, page)
		if err != nil {
			return nil, err
		}
		if len(pageResults) == 0 {
			break
		}
		remaining := limit - len(results)
		if len(pageResults) > remaining {
			pageResults = pageResults[:remaining]
		}
		results = append(results, pageResults...)
		if !hasNext {
			break
		}
	}
	return results, nil
}

type ciweimaoSessionResp struct {
	Code             int    `json:"code"`
	ChapterAccessKey string `json:"chapter_access_key"`
}

type ciweimaoDetailResp struct {
	Code           int      `json:"code"`
	EncryptKeys    []string `json:"encryt_keys"`
	ChapterContent string   `json:"chapter_content"`
}

type ciweimaoImageSessionResp struct {
	Code         int      `json:"code"`
	EncryptKeys  []string `json:"encryt_keys"`
	ImageCode    string   `json:"image_code"`
	AccessKey    string   `json:"access_key"`
	ErrorMessage string   `json:"error_message"`
}

func (s *CiweimaoSite) fetchCiweimaoChapterList(ctx context.Context, bookID string) (string, error) {
	form := url.Values{}
	form.Set("book_id", bookID)
	form.Set("chapter_id", "0")
	form.Set("orderby", "0")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ciweimaoChapterListURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", ciweimaoBaseURL)
	req.Header.Set("Referer", ciweimaoURL("/book/"+bookID))
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("ciweimao chapter list http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func (s *CiweimaoSite) fetchCiweimaoSession(ctx context.Context, chapterID string) (*ciweimaoSessionResp, error) {
	form := url.Values{}
	form.Set("chapter_id", chapterID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ciweimaoSessionURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", ciweimaoBaseURL)
	req.Header.Set("Referer", ciweimaoURL("/chapter/"+chapterID))
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ciweimao session http %d", resp.StatusCode)
	}
	var result ciweimaoSessionResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.ChapterAccessKey == "" {
		return nil, fmt.Errorf("ciweimao chapter_access_key missing")
	}
	return &result, nil
}

func (s *CiweimaoSite) fetchCiweimaoDetail(ctx context.Context, chapterID, accessKey string) (*ciweimaoDetailResp, error) {
	form := url.Values{}
	form.Set("chapter_id", chapterID)
	form.Set("chapter_access_key", accessKey)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ciweimaoDetailURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=UTF-8")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", ciweimaoBaseURL)
	req.Header.Set("Referer", ciweimaoURL("/chapter/"+chapterID))
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ciweimao detail http %d", resp.StatusCode)
	}
	var result ciweimaoDetailResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.ChapterContent == "" || len(result.EncryptKeys) == 0 {
		return nil, fmt.Errorf("ciweimao encrypted chapter payload missing")
	}
	return &result, nil
}

func (s *CiweimaoSite) fetchCiweimaoImageChapter(ctx context.Context, chapter model.Chapter, chapterURL string) (model.Chapter, error) {
	// The wap reader exposes the full VIP chapter image after opening a reader
	// session; the desktop image API can return only a short preview. Prefer
	// the wap flow and keep the old one as a fallback for chapters that still
	// require a desktop image code.
	if data, mediaType, err := s.fetchCiweimaoWapVIPImage(ctx, chapter.ID); err == nil && len(data) > 0 {
		chapter.Content = ciweimaoImageMarkdown(chapter.Title, mediaType, data)
		chapter.Downloaded = true
		return chapter, nil
	}
	session, err := s.fetchCiweimaoImageSession(ctx, chapter.ID, chapterURL)
	if err != nil {
		return chapter, err
	}
	imageCode, err := decryptCiweimao(session.ImageCode, session.EncryptKeys, session.AccessKey)
	if err != nil {
		return chapter, err
	}
	data, mediaType, err := s.fetchCiweimaoVIPImage(ctx, chapter.ID, chapterURL, imageCode)
	if err != nil {
		return chapter, err
	}
	if len(data) == 0 {
		return chapter, fmt.Errorf("ciweimao image chapter payload is empty")
	}
	chapter.Content = ciweimaoImageMarkdown(chapter.Title, mediaType, data)
	chapter.Downloaded = true
	return chapter, nil
}

func ciweimaoImageMarkdown(title, mediaType string, data []byte) string {
	alt := ciweimaoMarkdownAlt(title)
	if alt == "" {
		alt = "\u56fe\u7247"
	}
	return fmt.Sprintf("![%s](data:%s;base64,%s)", alt, mediaType, base64.StdEncoding.EncodeToString(data))
}

// fetchCiweimaoWapVIPImage follows the mobile reader flow: open an image
// session on wap.ciweimao.com, then load the full chapter image. The mobile
// endpoint renders the whole chapter once the session is active, while the
// desktop image-code path can truncate to a preview.
func (s *CiweimaoSite) fetchCiweimaoWapVIPImage(ctx context.Context, chapterID string) ([]byte, string, error) {
	chapterID = strings.TrimSpace(chapterID)
	if chapterID == "" {
		return nil, "", fmt.Errorf("ciweimao chapter id is empty")
	}
	referer := ciweimaoWapURL("/chapter/" + chapterID)
	sessionReq, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		ciweimaoWapBaseURL+"/chapter/ajax_get_image_session_code",
		nil,
	)
	if err != nil {
		return nil, "", err
	}
	sessionReq.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	sessionReq.Header.Set("X-Requested-With", "XMLHttpRequest")
	sessionReq.Header.Set("Origin", ciweimaoWapBaseURL)
	sessionReq.Header.Set("Referer", referer)
	sessionReq.Header.Set("User-Agent", defaultBrowserUserAgent)
	sessionResp, err := s.client.Do(sessionReq)
	if err != nil {
		return nil, "", err
	}
	defer sessionResp.Body.Close()
	if sessionResp.StatusCode < 200 || sessionResp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("ciweimao wap image session http %d", sessionResp.StatusCode)
	}
	var session ciweimaoImageSessionResp
	if err := json.NewDecoder(sessionResp.Body).Decode(&session); err != nil {
		return nil, "", err
	}
	if session.Code != 0 && session.Code != 100000 {
		if session.ErrorMessage != "" {
			return nil, "", fmt.Errorf("ciweimao wap image session failed: %s", session.ErrorMessage)
		}
		return nil, "", fmt.Errorf("ciweimao wap image session failed with code %d", session.Code)
	}

	values := url.Values{}
	values.Set("chapter_id", chapterID)
	values.Set("area_width", "750")
	values.Set("font_size", "28")
	values.Set("bg_color_name", "white")
	values.Set("text_color_name", "white")
	imageURL := ciweimaoWapBaseURL + "/chapter/book_chapter_image?" + values.Encode()
	imageReq, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", err
	}
	imageReq.Header.Set("Accept", "image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	imageReq.Header.Set("X-Requested-With", "XMLHttpRequest")
	imageReq.Header.Set("Origin", ciweimaoWapBaseURL)
	imageReq.Header.Set("Referer", referer)
	imageReq.Header.Set("User-Agent", defaultBrowserUserAgent)
	resp, err := s.client.Do(imageReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("ciweimao wap image http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 {
		return nil, "", fmt.Errorf("ciweimao wap image payload is empty")
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || !strings.HasPrefix(mediaType, "image/") {
		if sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(data))); strings.HasPrefix(sniffed, "image/") {
			mediaType = sniffed
		}
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return nil, "", fmt.Errorf("ciweimao wap image payload is not an image: %s", mediaType)
	}
	if err := validateCiweimaoChapterImage(data); err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

// validateCiweimaoChapterImage rejects the short "preview" strip the image
// endpoint can return when a chapter is not fully unlocked.
func validateCiweimaoChapterImage(data []byte) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("ciweimao image payload is not decodable: %w", err)
	}
	if cfg.Height < 1000 {
		return fmt.Errorf("ciweimao only returned a preview image (%dx%d); refresh the site cookie after unlocking/verifying this chapter", cfg.Width, cfg.Height)
	}
	return nil
}

func (s *CiweimaoSite) fetchCiweimaoImageSession(ctx context.Context, chapterID, referer string) (*ciweimaoImageSessionResp, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ciweimaoImageSessionURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/javascript, */*; q=0.01")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", ciweimaoBaseURL)
	req.Header.Set("Referer", referer)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ciweimao image session http %d", resp.StatusCode)
	}
	var result ciweimaoImageSessionResp
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if result.Code != 0 && result.Code != 100000 {
		if result.ErrorMessage != "" {
			return nil, fmt.Errorf("ciweimao image session failed: %s", result.ErrorMessage)
		}
		return nil, fmt.Errorf("ciweimao image session failed with code %d", result.Code)
	}
	if result.ImageCode == "" || len(result.EncryptKeys) == 0 || result.AccessKey == "" {
		return nil, fmt.Errorf("ciweimao image session payload missing for chapter %s", chapterID)
	}
	return &result, nil
}

func (s *CiweimaoSite) fetchCiweimaoVIPImage(ctx context.Context, chapterID, referer, imageCode string) ([]byte, string, error) {
	values := url.Values{}
	values.Set("chapter_id", chapterID)
	values.Set("area_width", "871")
	values.Set("font", "undefined")
	values.Set("font_size", "18")
	values.Set("image_code", imageCode)
	values.Set("bg_color_name", "white")
	values.Set("text_color_name", "white")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ciweimaoVIPImageURL+"?"+values.Encode(), nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	req.Header.Set("Origin", ciweimaoBaseURL)
	req.Header.Set("Referer", referer)
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("ciweimao image http %d", resp.StatusCode)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || !strings.HasPrefix(mediaType, "image/") {
		if sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(data))); strings.HasPrefix(sniffed, "image/") {
			mediaType = sniffed
		}
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return nil, "", fmt.Errorf("ciweimao image payload is not an image: %s", mediaType)
	}
	if err := validateCiweimaoChapterImage(data); err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

func (s *CiweimaoSite) searchPage(ctx context.Context, keyword string, page int) ([]model.SearchResult, bool, error) {
	if page < 1 {
		page = 1
	}
	markup, err := s.html.Get(ctx, ciweimaoSearchURL(keyword, page))
	if err != nil {
		return nil, false, err
	}
	return parseCiweimaoSearchResults(markup)
}

func ciweimaoSearchURL(keyword string, page int) string {
	if page < 1 {
		page = 1
	}
	return fmt.Sprintf(
		"https://www.ciweimao.com/get-search-book-list/0-0-0-0-0-0/%s/%s/%d",
		url.PathEscape("全部"),
		url.PathEscape(keyword),
		page,
	)
}

func parseCiweimaoSearchResults(markup string) ([]model.SearchResult, bool, error) {
	doc, err := parseHTML(markup)
	if err != nil {
		return nil, false, err
	}

	results := make([]model.SearchResult, 0)
	for _, item := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "li" && strings.TrimSpace(attrValue(n, "data-book-id")) != ""
	}) {
		bookID := strings.TrimSpace(attrValue(item, "data-book-id"))
		if bookID == "" {
			continue
		}

		titleLink := findFirst(item, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "a" && hasAncestorClass(n, "tit")
		})
		if titleLink == nil {
			titleLink = findFirst(item, func(n *html.Node) bool {
				return n.Type == html.ElementNode && n.Data == "a" && hasClass(n, "cover")
			})
		}

		var author, latest string
		for _, p := range findAll(item, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "p"
		}) {
			text := cleanText(nodeText(p))
			switch {
			case strings.HasPrefix(text, "小说作者："):
				author = strings.TrimSpace(strings.TrimPrefix(text, "小说作者："))
			case strings.HasPrefix(text, "最近更新："):
				text = strings.TrimSpace(strings.TrimPrefix(text, "最近更新："))
				if idx := strings.Index(text, "/"); idx >= 0 {
					text = strings.TrimSpace(text[idx+1:])
				}
				latest = text
			}
		}

		results = append(results, model.SearchResult{
			Site:          "ciweimao",
			BookID:        bookID,
			Title:         fallback(attrValue(titleLink, "title"), cleanText(nodeText(titleLink))),
			Author:        author,
			Description:   cleanText(nodeTextPreserveLineBreaks(findFirst(item, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "desc") }))),
			URL:           absolutizeURL(ciweimaoBaseURL, attrValue(titleLink, "href")),
			LatestChapter: latest,
			CoverURL: absolutizeURL(ciweimaoBaseURL, attrValue(findFirst(item, func(n *html.Node) bool {
				return n.Type == html.ElementNode && n.Data == "img" && hasAncestorClass(n, "cover")
			}), "src")),
		})
	}

	hasNext := findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "a" && strings.EqualFold(strings.TrimSpace(attrValue(n, "rel")), "next")
	}) != nil
	return results, hasNext, nil
}

const ciweimaoInlineImageMaxBytes = 12 << 20

func expandCiweimaoContentImages(ctx context.Context, s *CiweimaoSite, doc *html.Node, chapterURL string) {
	for _, image := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "img"
	}) {
		if image.Parent == nil {
			continue
		}
		src := firstNonEmptyAttr(image, "data-original", "data-src", "data-lazy-src", "src")
		if src == "" {
			continue
		}
		src = absolutizeURL(ciweimaoBaseURL, src)
		alt := firstNonEmptyAttr(image, "alt", "title")
		replacement := "[图片] " + src
		if s != nil && s.cfg.General.Output.IncludePicture && !strings.HasPrefix(src, "data:") && isCiweimaoImageHost(src) {
			if markdown := s.fetchCiweimaoInlineImageMarkdown(ctx, src, chapterURL, alt); markdown != "" {
				replacement = markdown
			}
		}
		placeholder := &html.Node{
			Type: html.TextNode,
			Data: "\n" + replacement + "\n",
		}
		image.Parent.InsertBefore(placeholder, image)
		removeNode(image)
	}
}

func (s *CiweimaoSite) fetchCiweimaoInlineImageMarkdown(ctx context.Context, src, referer, alt string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Accept", "image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", defaultBrowserUserAgent)
	resp, err := s.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, ciweimaoInlineImageMaxBytes+1))
	if err != nil || len(data) == 0 || len(data) > ciweimaoInlineImageMaxBytes {
		return ""
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") {
		if sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(data))); strings.HasPrefix(sniffed, "image/") {
			mediaType = sniffed
		}
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return ""
	}
	return ciweimaoImageMarkdown(alt, mediaType, data)
}

func decryptCiweimao(content string, keys []string, accessKey string) (string, error) {
	if len(keys) == 0 || accessKey == "" {
		return "", fmt.Errorf("ciweimao decrypt input missing")
	}
	selected := []string{keys[int(accessKey[len(accessKey)-1])%len(keys)], keys[int(accessKey[0])%len(keys)]}
	current := content
	for _, keyB64 := range selected {
		raw, err := base64.StdEncoding.DecodeString(current)
		if err != nil {
			return "", err
		}
		key, err := base64.StdEncoding.DecodeString(keyB64)
		if err != nil {
			return "", err
		}
		if len(raw) < aes.BlockSize {
			return "", fmt.Errorf("ciweimao ciphertext too short")
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return "", err
		}
		iv := raw[:aes.BlockSize]
		ciphertext := raw[aes.BlockSize:]
		if len(ciphertext)%aes.BlockSize != 0 {
			return "", fmt.Errorf("ciweimao ciphertext size invalid")
		}
		plain := make([]byte, len(ciphertext))
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
		plain, err = pkcs7Unpad(plain, aes.BlockSize)
		if err != nil {
			return "", err
		}
		current = string(plain)
	}
	return current, nil
}

func pkcs7Unpad(data []byte, size int) ([]byte, error) {
	if len(data) == 0 || len(data)%size != 0 {
		return nil, fmt.Errorf("invalid padding size")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > size || pad > len(data) {
		return nil, fmt.Errorf("invalid padding")
	}
	for _, b := range data[len(data)-pad:] {
		if int(b) != pad {
			return nil, fmt.Errorf("invalid padding")
		}
	}
	return data[:len(data)-pad], nil
}

func extractCiweimaoTitle(markup string) string {
	doc, err := parseHTML(markup)
	if err != nil {
		return ""
	}
	node := findFirst(doc, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "h1" && hasClass(n, "chapter") })
	return cleanText(nodeText(node))
}

func ciweimaoPath(raw string) string {
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		parsed, err := normalizeURL(raw)
		if err == nil {
			return parsed.Path
		}
	}
	return raw
}

func ciweimaoURL(path string) string {
	return strings.TrimRight(ciweimaoBaseURL, "/") + path
}

func ciweimaoWapURL(path string) string {
	return strings.TrimRight(ciweimaoWapBaseURL, "/") + path
}

func parseCiweimaoChapters(doc *html.Node, baseURL string, includeLocked bool) []model.Chapter {
	if doc == nil {
		return nil
	}
	if chapters := parseCiweimaoDesktopChapters(doc, baseURL, includeLocked); len(chapters) > 0 {
		return chapters
	}
	return parseCiweimaoMobileChapters(doc, baseURL, includeLocked)
}

func parseCiweimaoDesktopChapters(doc *html.Node, baseURL string, includeLocked bool) []model.Chapter {
	chapters := make([]model.Chapter, 0)
	seen := make(map[string]struct{})
	currentVolume := "\u6b63\u6587"
	for _, box := range findAll(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "book-chapter-box")
	}) {
		if title := cleanText(nodeText(findFirst(box, func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == "h4" && hasClass(n, "sub-tit") }))); title != "" {
			currentVolume = title
		}
		for _, a := range findAll(box, func(n *html.Node) bool {
			return n.Type == html.ElementNode && n.Data == "a" && hasAncestorClass(n, "book-chapter-list")
		}) {
			appendCiweimaoCatalogChapter(&chapters, seen, a, baseURL, currentVolume, includeLocked)
		}
	}
	return chapters
}

func parseCiweimaoMobileChapters(doc *html.Node, baseURL string, includeLocked bool) []model.Chapter {
	root := findFirst(doc, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "cnt-box") && hasClass(n, "catalogue")
	})
	if root == nil {
		root = doc
	}

	chapters := make([]model.Chapter, 0)
	seen := make(map[string]struct{})
	currentVolume := "\u6b63\u6587"
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.ElementNode {
			if n.Data == "h2" {
				if title := cleanText(nodeText(n)); title != "" {
					currentVolume = title
				}
			}
			if n.Data == "a" {
				appendCiweimaoCatalogChapter(&chapters, seen, n, baseURL, currentVolume, includeLocked)
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return chapters
}

func appendCiweimaoCatalogChapter(chapters *[]model.Chapter, seen map[string]struct{}, a *html.Node, baseURL, currentVolume string, includeLocked bool) {
	href := strings.TrimSpace(attrValue(a, "href"))
	match := ciweimaoChapterRe.FindStringSubmatch(ciweimaoPath(href))
	if len(match) != 2 {
		return
	}
	chapterID := match[1]
	if _, ok := seen[chapterID]; ok {
		return
	}
	locked := findFirst(a, func(n *html.Node) bool {
		return n.Type == html.ElementNode && n.Data == "i" && hasClassContains(n, "icon-lock")
	}) != nil
	if locked && !includeLocked {
		return
	}
	seen[chapterID] = struct{}{}
	*chapters = append(*chapters, model.Chapter{
		ID:     chapterID,
		Title:  cleanText(nodeText(a)),
		URL:    absolutizeURL(baseURL, href),
		Volume: currentVolume,
		Order:  len(*chapters) + 1,
	})
}

func ciweimaoMarkdownAlt(value string) string {
	value = strings.TrimSpace(value)
	value = strings.NewReplacer("[", "", "]", "", "\r", " ", "\n", " ").Replace(value)
	return strings.TrimSpace(value)
}

func isCiweimaoImageHost(rawURL string) bool {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if isCiweimaoHost(host) {
		return true
	}
	return host == "hbooker.com" || strings.HasSuffix(host, ".hbooker.com")
}

func isCiweimaoHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimSuffix(host, ".")
	return host == "ciweimao.com" || strings.HasSuffix(host, ".ciweimao.com")
}

func (s *CiweimaoSite) resolveCiweimaoChapterBookID(chapterID, canonical string) string {
	chapterID = strings.TrimSpace(chapterID)
	if chapterID == "" {
		return ""
	}
	candidates := []string{
		strings.TrimSpace(canonical),
		ciweimaoURL("/chapter/" + chapterID),
		ciweimaoWapURL("/chapter/" + chapterID),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, len(candidates))
	for _, rawURL := range candidates {
		if rawURL == "" {
			continue
		}
		if _, ok := seen[rawURL]; ok {
			continue
		}
		seen[rawURL] = struct{}{}
		markup, err := s.html.Get(ctx, rawURL)
		if err != nil {
			continue
		}
		if bookID := extractCiweimaoChapterBookID(markup); bookID != "" {
			return bookID
		}
	}
	return ""
}

func extractCiweimaoChapterBookID(markup string) string {
	if match := ciweimaoChapterBookIDScriptRe.FindStringSubmatch(markup); len(match) == 2 {
		return strings.TrimSpace(match[1])
	}
	if match := ciweimaoBookHrefRe.FindStringSubmatch(markup); len(match) == 2 {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func removeNode(n *html.Node) {
	if n == nil || n.Parent == nil {
		return
	}
	n.Parent.RemoveChild(n)
}
