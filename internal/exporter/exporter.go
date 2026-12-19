package exporter

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	stdhtml "html"
	"html/template"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	neturl "net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/fileutil"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	xdraw "golang.org/x/image/draw"
	xwebp "golang.org/x/image/webp"
)

type Service struct{}

const (
	bookInfoPageID    = "book-info"
	bookInfoPageHref  = "cover.xhtml"
	bookInfoPageTitle = "书籍信息"
)

type epubAsset struct {
	ID        string
	Href      string
	MediaType string
	Data      []byte
}

type epubPackage struct {
	OPF          string
	Nav          string
	ChapterFiles map[string]string
	Assets       []*epubAsset
}

type chapterBlock struct {
	Paragraph string
	ImageURL  string
}

type epubAssetFetcher struct {
	client       *http.Client
	assets       []*epubAsset
	byURL        map[string]*epubAsset
	inflight     map[string]*assetFetchFuture
	counter      int
	referer      string
	aggressiveES bool
	mu           sync.Mutex
}

type assetFetchFuture struct {
	done  chan struct{}
	asset *epubAsset
	err   error
}

const defaultAssetUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/136.0.0.0 Safari/537.36"

const (
	chapterImagePlaceholder             = "[\u56fe\u7247]"
	chapterImageLabelSimplified         = "\u56fe\u7247"
	chapterImageLabelTraditional        = "\u5716\u7247"
	chapterIllustrationLabelSimplified  = "\u63d2\u56fe"
	chapterIllustrationLabelTraditional = "\u63d2\u5716"
)

var chapterImageRe = regexp.MustCompile(fmt.Sprintf("^\\[(?:%s|%s|%s|%s|\\?\\?)\\]\\s*(\\S+)\\s*$",
	chapterImageLabelSimplified,
	chapterImageLabelTraditional,
	chapterIllustrationLabelSimplified,
	chapterIllustrationLabelTraditional,
))

var markdownImageRe = regexp.MustCompile(`!\[[^\]]*\]\(([^)\s]+)\)`)
var htmlImgTagRe = regexp.MustCompile(`(?is)<img\b[^>]*>`)
var htmlAttrDoubleQuotedRe = regexp.MustCompile(`(?i)([a-z0-9_:-]+)\s*=\s*"([^"]*)"`)
var htmlAttrSingleQuotedRe = regexp.MustCompile(`(?i)([a-z0-9_:-]+)\s*=\s*'([^']*)'`)

var (
	chapterTitleCNNumberRe  = regexp.MustCompile(`^((?:第[零一二两兩三四五六七八九十百千万萬〇○0-9]+[卷部篇册冊]\s+)?第[零一二两兩三四五六七八九十百千万萬〇○0-9]+[章节節回话話集篇幕部卷折段辑輯番](?:\s*[（(][上中下前后前後一二三四五六七八九十0-9]+[）)])?)\s*[:：、.\-—–·\s\x{3000}]+\s*(.+)$`)
	chapterTitleCNSpecialRe = regexp.MustCompile(`^((?:序章|楔子|引子|前言|序言|序幕|尾[声聲]|终章|終章|[后後][记記]|番外|外[传傳]|[间間]章|幕[间間]|特[别別]篇|特典)(?:[零一二两兩三四五六七八九十百千万萬〇○0-9]+)?)\s*[:：、.\-—–·\s\x{3000}]+\s*(.+)$`)
	chapterTitleENRe        = regexp.MustCompile(`(?i)^((?:chapter|ch\.?|episode|ep\.?|part|section|act)\s*[0-9]+(?:\.[0-9]+)?|(?:prologue|epilogue|interlude)(?:\s*[0-9]+)?)\s*[:：.\-—–·\s\x{3000}]+\s*(.+)$`)
	chapterTitleBareNumRe   = regexp.MustCompile(`^(\d{1,5})(?:\s*[:：、.\-—–·]\s*|[\s\x{3000}]+)(.+)$`)
)

func New() *Service {
	return &Service{}
}

func (s *Service) Export(book *model.Book, site string, cfg config.OutputConfig, outputDir string, formats []string) ([]string, error) {
	if book == nil {
		return nil, fmt.Errorf("book is nil")
	}
	if len(formats) == 0 {
		formats = cfg.Formats
	}
	if len(formats) == 0 {
		formats = []string{"txt"}
	}

	if strings.Trim(sanitize(site), ". ") == "" || outputDir == "" {
		return nil, fmt.Errorf("invalid export directory")
	}
	// Keep missing entries visible in every format without marking the
	// stored chapters as downloaded. Subsequent downloads can retry them.
	if site == "biquge345" && cfg.RenderMissingChapter {
		book = book.Clone()
		for i, ch := range book.Chapters {
			if strings.TrimSpace(ch.Content) == "" {
				book.Chapters[i].Content = "【本章正文暂缺，书源未返回有效内容。】"
			}
		}
	}
	created := make([]string, 0, len(formats))
	for _, format := range formats {
		format = strings.ToLower(strings.TrimSpace(format))
		if format == "" {
			continue
		}

		filename := buildFilename(book, site, cfg, format)
		path := filepath.Join(outputDir, sanitize(site), filename)
		if slices.Contains(created, path) {
			continue
		}
		err := fileutil.Replace(path, func(w io.Writer) error {
			switch format {
			case "txt":
				return writeTXT(w, book)
			case "html":
				return writeHTML(w, book)
			case "epub":
				return renderEPUB(w, book, cfg)
			default:
				return fmt.Errorf("unsupported export format: %s", format)
			}
		})
		if err != nil {
			return created, err
		}
		created = append(created, path)
	}

	return created, nil
}

func buildFilename(book *model.Book, site string, cfg config.OutputConfig, format string) string {
	name := strings.TrimSpace(cfg.FilenameTemplate)
	if name == "" || looksLikeLocalPath(name) {
		name = "{title}_{author}"
	}
	bookID := filenameBookID(book)
	name = strings.ReplaceAll(name, "{title}", filenameBookTitle(book, bookID))
	name = strings.ReplaceAll(name, "{author}", filenameBookAuthor(book))
	name = strings.ReplaceAll(name, "{site}", fallback(site, "site"))
	name = strings.ReplaceAll(name, "{book_id}", fallback(bookID, "id"))
	name = sanitize(name)
	if cfg.AppendTimestamp {
		name += "_" + time.Now().Format("20060102_150405")
	}
	return name + "." + extensionFor(format)
}

func filenameBookTitle(book *model.Book, bookID string) string {
	if book != nil {
		if title := cleanFilenameMetadata(book.Title); title != "" {
			return title
		}
	}
	return fallback(bookID, "book")
}

func filenameBookAuthor(book *model.Book) string {
	if book != nil {
		if author := cleanFilenameMetadata(book.Author); author != "" {
			return author
		}
	}
	return "unknown"
}

func filenameBookID(book *model.Book) string {
	if book == nil {
		return ""
	}
	if id := cleanFilenameMetadata(book.ID); id != "" {
		return id
	}
	return bookIDFromSourceURL(book.SourceURL)
}

func cleanFilenameMetadata(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." || looksLikeLocalPath(value) {
		return ""
	}
	return value
}

func looksLikeLocalPath(value string) bool {
	normalized := strings.ReplaceAll(strings.TrimSpace(value), "\\", "/")
	if strings.HasPrefix(normalized, "./") || strings.HasPrefix(normalized, "../") || strings.HasPrefix(normalized, "/") {
		return true
	}
	if len(normalized) >= 3 && ((normalized[0] >= 'A' && normalized[0] <= 'Z') || (normalized[0] >= 'a' && normalized[0] <= 'z')) && normalized[1] == ':' && normalized[2] == '/' {
		return true
	}
	return false
}

func bookIDFromSourceURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	parsed, err := neturl.Parse(rawURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	for idx, part := range parts {
		switch strings.ToLower(part) {
		case "book", "info", "read":
			if idx+1 < len(parts) {
				return cleanFilenameMetadata(parts[idx+1])
			}
		}
	}
	for idx := len(parts) - 1; idx >= 0; idx-- {
		if id := cleanFilenameMetadata(parts[idx]); id != "" {
			return id
		}
	}
	return ""
}

func extensionFor(format string) string {
	switch format {
	case "epub":
		return "epub"
	case "html":
		return "html"
	default:
		return "txt"
	}
}

func writeTXT(w io.Writer, book *model.Book) error {
	buf := bufio.NewWriter(w)
	fmt.Fprintf(buf, "%s\nAuthor: %s\n", book.Title, book.Author)
	if book.Description != "" {
		fmt.Fprintf(buf, "\n%s\n", book.Description)
	}
	for _, ch := range book.Chapters {
		fmt.Fprintf(buf, "\n\n# %s\n\n", ch.Title)
		buf.WriteString(normalizeTXTChapterContent(ch.Content))
		if err := buf.WriteByte('\n'); err != nil {
			return err
		}
	}
	return buf.Flush()
}

func normalizeTXTChapterContent(content string) string {
	blocks := parseChapterBlocks(content)
	if len(blocks) == 0 {
		return strings.TrimSpace(normalizeExportInlineWhitespace(strings.ReplaceAll(content, "\r\n", "\n")))
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if imageURL := strings.TrimSpace(block.ImageURL); imageURL != "" {
			if isDataImageURL(imageURL) {
				parts = append(parts, chapterImagePlaceholder+" \u5185\u5d4c\u56fe\u7247")
				continue
			}
			parts = append(parts, chapterImagePlaceholder+" "+imageURL)
			continue
		}
		paragraph := strings.TrimSpace(normalizeExportInlineWhitespace(strings.ReplaceAll(block.Paragraph, "\r\n", "\n")))
		if paragraph == "" {
			continue
		}
		for line := range strings.SplitSeq(paragraph, "\n") {
			if line = strings.TrimSpace(line); line != "" {
				parts = append(parts, "    "+line)
			}
		}
	}
	if len(parts) == 0 {
		return strings.TrimSpace(normalizeExportInlineWhitespace(strings.ReplaceAll(content, "\r\n", "\n")))
	}
	return strings.Join(parts, "\n\n\n")
}

func writeHTML(w io.Writer, book *model.Book) error {
	buf := bufio.NewWriter(w)
	fmt.Fprintf(buf, "<!doctype html><html><head><meta charset=\"utf-8\"><title>%s</title>", escapeHTML(book.Title))
	buf.WriteString("<style>body{font-family:Georgia,serif;max-width:900px;margin:40px auto;padding:0 16px;line-height:1.8;}h1,h2{line-height:1.2;}article{margin:24px 0 40px;}pre{white-space:pre-wrap;font-family:inherit;}</style>")
	buf.WriteString("</head><body>")
	fmt.Fprintf(buf, "<h1>%s</h1><p><strong>%s</strong></p>", escapeHTML(book.Title), escapeHTML(book.Author))
	if book.Description != "" {
		fmt.Fprintf(buf, "<p style=\"white-space:pre-line;\">%s</p>", escapeHTMLPreserveNewlines(book.Description))
	}
	for _, chapter := range book.Chapters {
		fmt.Fprintf(buf, "<article><h2>%s</h2><pre>%s</pre></article>", escapeHTML(chapter.Title), escapeHTML(chapter.Content))
	}
	buf.WriteString("</body></html>")
	return buf.Flush()
}

// epubStylesheet combines the built-in stylesheet with the optional user CSS
// file and inline CSS. File contents come first so inline text can override
// them.
func epubStylesheet(cfg config.OutputConfig) ([]byte, error) {
	css := defaultEPUBCSS
	if path := strings.TrimSpace(cfg.EPUBCSSFile); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read epub css file %q: %w", path, err)
		}
		css += "\n" + string(data)
	}
	if extra := strings.TrimSpace(cfg.EPUBCSS); extra != "" {
		css += "\n" + extra
	}
	return []byte(css), nil
}

func renderEPUB(w io.Writer, book *model.Book, cfg config.OutputConfig) error {
	css, err := epubStylesheet(cfg)
	if err != nil {
		return err
	}
	build := buildEPUBContent
	esj := strings.EqualFold(strings.TrimSpace(book.Site), "esjzone")
	if esj {
		build = buildEPUBContentLikeESJScript
	}
	pkg, err := build(book)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	return errors.Join(pkg.writeArchive(zw, css, esj), zw.Close())
}

// EPUB requires the first entry to be the uncompressed mimetype. The OPF
// spine, not the ZIP directory, defines chapter reading order.
func (pkg *epubPackage) writeArchive(zw *zip.Writer, css []byte, esj bool) error {
	if err := writeZipFile(zw, "mimetype", []byte("application/epub+zip")); err != nil {
		return err
	}
	if esj {
		for _, dir := range []string{"META-INF/", "OEBPS/"} {
			if err := writeZipDir(zw, dir); err != nil {
				return err
			}
		}
	}
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"META-INF/container.xml", []byte(containerXML)}, {"OEBPS/styles.css", css},
		{"OEBPS/nav.xhtml", []byte(pkg.Nav)}, {"OEBPS/content.opf", []byte(pkg.OPF)},
	} {
		if err := writeZipFile(zw, f.name, f.data); err != nil {
			return err
		}
	}
	for _, asset := range pkg.Assets {
		if err := writeZipFile(zw, "OEBPS/"+asset.Href, asset.Data); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(pkg.ChapterFiles)) {
		if err := writeZipFile(zw, "OEBPS/"+name, []byte(pkg.ChapterFiles[name])); err != nil {
			return err
		}
	}
	return nil
}

func buildEPUBContentLikeESJScript(book *model.Book) (*epubPackage, error) {
	type chapterImage struct {
		url      string
		fileName string
	}
	type chapterBuild struct {
		title  string
		name   string
		body   string
		images []chapterImage
	}

	chapterBuilds := make([]chapterBuild, 0, len(book.Chapters))
	allImageURLs := make([]string, 0)
	for idx, chapter := range book.Chapters {
		fileName := fmt.Sprintf("chap_%d.xhtml", idx+1)
		title := fallback(strings.TrimSpace(chapter.Title), fmt.Sprintf("第%d章", idx+1))
		blocks := parseChapterBlocks(chapter.Content)
		imageIndex := 0
		images := make([]chapterImage, 0)
		bodyParts := make([]string, 0, len(blocks))
		hasTextParagraph := false
		hasImageBlock := false
		for _, block := range blocks {
			if strings.TrimSpace(block.ImageURL) != "" {
				imgName := fmt.Sprintf("img_%d_%d", idx, imageIndex)
				images = append(images, chapterImage{url: strings.TrimSpace(block.ImageURL), fileName: imgName})
				allImageURLs = append(allImageURLs, strings.TrimSpace(block.ImageURL))
				bodyParts = append(bodyParts, fmt.Sprintf(`<p><img class="fr-fic fr-dib" src="%s" style="max-width: 100%%;" /></p>`, imgName))
				hasImageBlock = true
				imageIndex++
				continue
			}
			if paragraphHTML := buildEPUBParagraphHTML(block.Paragraph); paragraphHTML != "" {
				bodyParts = append(bodyParts, paragraphHTML)
				hasTextParagraph = true
			}
		}
		if hasImageBlock && !hasTextParagraph {
			bodyParts = append(bodyParts, "<p><br /></p>                                  ")
		}
		chapterXHTML := fmt.Sprintf(
			"<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"+
				"            <html xmlns=\"http://www.w3.org/1999/xhtml\">\n"+
				"              <head><title>%s</title><style>%s</style><link rel=\"stylesheet\" type=\"text/css\" href=\"styles.css\"/></head>\n"+
				"              <body>\n"+
				"                %s\n"+
				"                <div>%s</div>\n"+
				"              </body>\n"+
				"            </html>",
			escapeHTML(title),
			esjEPUBParagraphCSS,
			buildEPUBChapterHeadingHTML(title),
			strings.Join(bodyParts, "\n"),
		)
		chapterBuilds = append(chapterBuilds, chapterBuild{title: title, name: fileName, body: chapterXHTML, images: images})
	}

	type imageBlob struct {
		data      []byte
		mediaType string
	}
	imageBlobCache := make(map[string]imageBlob)
	var cacheMu sync.Mutex
	prefetchImages(uniqueStrings(allImageURLs), 6, func(url string) {
		data, mediaType, err := downloadAssetForESJ(url, esjExportReferer)
		if err != nil {
			return
		}
		data, mediaType, err = compressImageForESJ(data, mediaType)
		if err == nil {
			cacheMu.Lock()
			imageBlobCache[url] = imageBlob{data, mediaType}
			cacheMu.Unlock()
		}
	})
	assets := make([]*epubAsset, 0)
	manifestItems := []string{
		`<item id="css" href="styles.css" media-type="text/css"/>`,
		fmt.Sprintf(`<item id="%s" href="%s" media-type="application/xhtml+xml"/>`, bookInfoPageID, bookInfoPageHref),
		`<item id="nav" href="nav.xhtml" properties="nav" media-type="application/xhtml+xml"/>`,
	}
	spineItems := []string{fmt.Sprintf(`<itemref idref="%s"/>`, bookInfoPageID)}
	navPoints := []string{fmt.Sprintf(`<li><a href="%s">%s</a></li>`, bookInfoPageHref, escapeHTML(bookInfoPageTitle))}
	chapterFiles := make(map[string]string, len(chapterBuilds)+1)
	coverImageHref := ""

	if strings.TrimSpace(book.CoverURL) != "" {
		coverData, coverType, err := downloadAssetForESJ(book.CoverURL, esjExportReferer)
		if err == nil && len(coverData) > 0 {
			ext := imageExtensionForESJ(coverType)
			coverName := "cover." + ext
			coverImageHref = coverName
			assets = append(assets, &epubAsset{ID: "cover-image", Href: coverName, MediaType: coverType, Data: coverData})
			manifestItems = append(manifestItems, fmt.Sprintf(`<item id="cover-image" href="%s" media-type="%s" properties="cover-image"/>`, coverName, coverType))
		}
	}
	chapterFiles[bookInfoPageHref] = buildCoverPage(fallback(book.Title, book.ID), fallback(book.Author, "unknown"), book.Description, coverImageHref)

	for idx, chap := range chapterBuilds {
		chapterID := fmt.Sprintf("chap_%d", idx+1)
		chapterFiles[chap.name] = chap.body
		spineItems = append(spineItems, fmt.Sprintf(`<itemref idref="%s"/>`, chapterID))
		navPoints = append(navPoints, fmt.Sprintf(`<li><a href="%s">%s</a></li>`, chap.name, escapeHTML(chap.title)))

		for _, image := range chap.images {
			cached := imageBlobCache[image.url]
			if len(cached.data) == 0 {
				continue
			}
			ext := imageExtensionForESJ(cached.mediaType)
			name := image.fileName + "." + ext
			chapterFiles[chap.name] = strings.ReplaceAll(chapterFiles[chap.name], `src="`+image.fileName+`"`, `src="`+name+`"`)
			assetID := strings.ReplaceAll(name, ".", "_")
			assets = append(assets, &epubAsset{ID: assetID, Href: name, MediaType: cached.mediaType, Data: cached.data})
			manifestItems = append(manifestItems, fmt.Sprintf(`<item id="%s" href="%s" media-type="%s" />`, assetID, name, cached.mediaType))
		}
		manifestItems = append(manifestItems, fmt.Sprintf(`<item id="%s" href="%s" media-type="application/xhtml+xml"/>`, chapterID, chap.name))
	}

	nav := fmt.Sprintf(esjNavTemplate, strings.Join(navPoints, ""))
	coverMeta := ""
	if coverImageHref != "" {
		coverMeta = `<meta name="cover" content="cover-image" />`
	}
	uid := fmt.Sprintf("id-%d", time.Now().UTC().UnixMilli())
	opf := fmt.Sprintf(esjContentOPFTemplate,
		escapeHTML(fallback(book.Title, "未知书名")),
		uid,
		escapeHTML(fallback(book.Author, "")),
		time.Now().UTC().Format(time.RFC3339),
		coverMeta,
		strings.Join(manifestItems, "\n"),
		strings.Join(spineItems, "\n"),
	)

	return &epubPackage{OPF: opf, Nav: nav, ChapterFiles: chapterFiles, Assets: assets}, nil
}

// esjExportReferer 是 ESJ Zone 资源下载的 Referer。
// 站点域名已从 esjzone.cc 迁移到 esjzone.one。
const esjExportReferer = "https://www.esjzone.one/"

func downloadAssetForESJ(rawURL, referer string) ([]byte, string, error) {
	rawURL = normalizeAssetURL(rawURL, referer)
	if rawURL == "" {
		return nil, "", fmt.Errorf("empty asset url")
	}
	if isDataImageURL(rawURL) {
		return decodeDataImageURL(rawURL)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("User-Agent", defaultAssetUserAgent)
		req.Header.Set("Accept", "image/*,*/*;q=0.8")
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(250*(attempt+1)) * time.Millisecond)
			continue
		}
		data, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			time.Sleep(time.Duration(250*(attempt+1)) * time.Millisecond)
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastErr = fmt.Errorf("http %d for %s", resp.StatusCode, rawURL)
			time.Sleep(time.Duration(250*(attempt+1)) * time.Millisecond)
			continue
		}
		mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		if mediaType == "" {
			if ext := strings.ToLower(path.Ext(resp.Request.URL.Path)); ext != "" {
				mediaType = mime.TypeByExtension(ext)
			}
		}
		if mediaType == "" {
			mediaType = "image/jpeg"
		}
		return data, normalizeImageMediaTypeForESJ(mediaType), nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("download failed: %s", rawURL)
	}
	return nil, "", lastErr
}

func compressImageForESJ(data []byte, mediaType string) ([]byte, string, error) {
	img, err := decodeRasterImage(data, normalizeImageMediaTypeForESJ(mediaType))
	if err != nil {
		return data, normalizeImageMediaTypeForESJ(mediaType), nil
	}
	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return data, normalizeImageMediaTypeForESJ(mediaType), nil
	}
	maxWidth := 800
	targetW := width
	targetH := height
	if width > maxWidth {
		targetW = maxWidth
		targetH = int(math.Round(float64(height) * (float64(maxWidth) / float64(width))))
		if targetH < 1 {
			targetH = 1
		}
	}
	canvas := image.NewRGBA(image.Rect(0, 0, targetW, targetH))
	for y := 0; y < targetH; y++ {
		for x := 0; x < targetW; x++ {
			canvas.Set(x, y, image.White)
		}
	}
	xdraw.ApproxBiLinear.Scale(canvas, canvas.Bounds(), img, bounds, xdraw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, canvas, &jpeg.Options{Quality: 70}); err != nil {
		return data, normalizeImageMediaTypeForESJ(mediaType), nil
	}
	return out.Bytes(), "image/jpeg", nil
}

func normalizeImageMediaTypeForESJ(mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	switch mediaType {
	case "image/png", "image/gif", "image/webp", "image/bmp", "image/jpeg", "image/jpg":
		if mediaType == "image/jpg" {
			return "image/jpeg"
		}
		return mediaType
	default:
		return "image/jpeg"
	}
}

func imageExtensionForESJ(mediaType string) string {
	switch normalizeImageMediaTypeForESJ(mediaType) {
	case "image/png":
		return "png"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	case "image/bmp":
		return "bmp"
	default:
		return "jpg"
	}
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func buildEPUBContent(book *model.Book) (*epubPackage, error) {
	fetcher := newEPUBAssetFetcher(book)
	manifestItems := []string{
		`<item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>`,
		`<item id="css" href="styles.css" media-type="text/css"/>`,
		fmt.Sprintf(`<item id="%s" href="%s" media-type="application/xhtml+xml"/>`, bookInfoPageID, bookInfoPageHref),
	}
	spineItems := []string{fmt.Sprintf(`<itemref idref="%s"/>`, bookInfoPageID)}
	navPoints := []string{fmt.Sprintf(`<li><a href="%s">%s</a></li>`, bookInfoPageHref, escapeHTML(bookInfoPageTitle))}
	chapterFiles := make(map[string]string, len(book.Chapters)+1)
	chapterBlocksByFile := make(map[string][]chapterBlock, len(book.Chapters))
	chapterByFile := make(map[string]model.Chapter, len(book.Chapters))
	imageURLs := make([]string, 0)
	seenImageURL := make(map[string]struct{})

	coverImageHref := ""
	coverImageID := ""
	if asset, err := fetcher.ResolveImage(book.CoverURL); err == nil && asset != nil {
		coverImageHref = asset.Href
		coverImageID = asset.ID
		manifestItems = append(manifestItems, fmt.Sprintf(`<item id="%s" href="%s" media-type="%s" properties="cover-image"/>`, asset.ID, asset.Href, asset.MediaType))
	}
	chapterFiles[bookInfoPageHref] = buildCoverPage(fallback(book.Title, book.ID), fallback(book.Author, "unknown"), book.Description, coverImageHref)

	for idx, chapter := range book.Chapters {
		fileName := fmt.Sprintf("chapter-%03d.xhtml", idx+1)
		itemID := fmt.Sprintf("chapter-%03d", idx+1)
		blocks := parseChapterBlocks(chapter.Content)
		chapterBlocksByFile[fileName] = blocks
		chapterByFile[fileName] = chapter
		for _, block := range blocks {
			if block.ImageURL == "" {
				continue
			}
			if _, ok := seenImageURL[block.ImageURL]; ok {
				continue
			}
			seenImageURL[block.ImageURL] = struct{}{}
			imageURLs = append(imageURLs, block.ImageURL)
		}
		manifestItems = append(manifestItems, fmt.Sprintf(`<item id="%s" href="%s" media-type="application/xhtml+xml"/>`, itemID, fileName))
		spineItems = append(spineItems, fmt.Sprintf(`<itemref idref="%s"/>`, itemID))
		navPoints = append(navPoints, fmt.Sprintf(`<li><a href="%s">%s</a></li>`, fileName, escapeHTML(chapter.Title)))
	}

	fetcher.PrefetchImages(imageURLs, 6)
	for fileName, chapter := range chapterByFile {
		chapterFiles[fileName] = buildChapterPageWithBlocks(book.Title, chapter, chapterBlocksByFile[fileName], fetcher)
	}

	for _, asset := range fetcher.Assets() {
		if asset.Href == coverImageHref {
			continue
		}
		manifestItems = append(manifestItems, fmt.Sprintf(`<item id="%s" href="%s" media-type="%s"/>`, asset.ID, asset.Href, asset.MediaType))
	}

	coverMeta := ""
	if coverImageID != "" {
		coverMeta = fmt.Sprintf(`<meta name="cover" content="%s"/>`, coverImageID)
	}

	bookUUID := makeBookUUID(book)
	opf := fmt.Sprintf(contentOPFTemplate,
		bookUUID,
		escapeHTML(fallback(book.Title, book.ID)),
		escapeHTML(fallback(book.Author, "unknown")),
		time.Now().UTC().Format(time.RFC3339),
		coverMeta,
		strings.Join(manifestItems, "\n    "),
		strings.Join(spineItems, "\n    "),
	)
	navTitle := escapeHTML(fallback(book.Title, book.ID))
	nav := fmt.Sprintf(navTemplate, navTitle, navTitle, strings.Join(navPoints, "\n      "))
	return &epubPackage{
		OPF:          opf,
		Nav:          nav,
		ChapterFiles: chapterFiles,
		Assets:       fetcher.Assets(),
	}, nil
}

func makeBookUUID(book *model.Book) string {
	seed := fmt.Sprintf("%s:%s:%s", book.Site, book.ID, book.Title)
	sum := sha1.Sum([]byte(seed))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		uint32(b[0])<<24|uint32(b[1])<<16|uint32(b[2])<<8|uint32(b[3]),
		uint16(b[4])<<8|uint16(b[5]),
		uint16(b[6])<<8|uint16(b[7]),
		uint16(b[8])<<8|uint16(b[9]),
		uint64(b[10])<<40|uint64(b[11])<<32|uint64(b[12])<<24|uint64(b[13])<<16|uint64(b[14])<<8|uint64(b[15]),
	)
}

func buildCoverPage(title, author, description, coverImageHref string) string {
	image := ""
	if strings.TrimSpace(coverImageHref) != "" {
		image = fmt.Sprintf(`<figure class="cover-art"><img src="%s" alt="%s"/></figure>`, escapeHTML(coverImageHref), escapeHTML(title))
	}
	descriptionSection := ""
	if strings.TrimSpace(description) != "" {
		descriptionSection = fmt.Sprintf(`<section class="book-description"><h2>简介</h2><p style="white-space:pre-line;">%s</p></section>`, escapeHTMLPreserveNewlines(description))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml">
<head><title>%s</title><link rel="stylesheet" type="text/css" href="styles.css"/></head>
<body><section class="cover">%s<h1>%s</h1><p class="author">%s</p>%s</section></body>
</html>`, escapeHTML(title), image, escapeHTML(title), escapeHTML(author), descriptionSection)
}

func escapeHTMLPreserveNewlines(value string) string {
	return strings.ReplaceAll(escapeHTML(value), "\n", "<br/>")
}

func buildChapterPageWithBlocks(bookTitle string, chapter model.Chapter, blocks []chapterBlock, fetcher *epubAssetFetcher) string {
	body := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.ImageURL == "" {
			if paragraphHTML := buildEPUBParagraphHTML(block.Paragraph); paragraphHTML != "" {
				body = append(body, paragraphHTML)
			}
			continue
		}
		asset, err := fetcher.ResolveImage(block.ImageURL)
		if err != nil || asset == nil {
			body = append(body, "<p>"+escapeHTML(chapterImagePlaceholder+" "+block.ImageURL)+"</p>")
			continue
		}
		body = append(body, fmt.Sprintf(`<figure class="illustration"><img src="%s" alt="%s"/></figure>`, escapeHTML(asset.Href), escapeHTML(chapter.Title)))
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml">
<head><title>%s - %s</title><link rel="stylesheet" type="text/css" href="styles.css"/></head>
<body><article>%s%s</article></body>
</html>`, escapeHTML(bookTitle), escapeHTML(chapter.Title), buildEPUBChapterHeadingHTML(chapter.Title), strings.Join(body, ""))
}

// splitEPUBChapterTitle splits a chapter title like "第三章 抽旱烟，挂帘子"
// into its leading chapter number/label and chapter name so EPUB headings can
// render them on separate lines and let user CSS style each part independently.
func splitEPUBChapterTitle(title string) (num, name string, ok bool) {
	cleaned := strings.TrimSpace(normalizeExportInlineWhitespace(strings.ReplaceAll(title, "\r\n", "\n")))
	if cleaned == "" {
		return "", "", false
	}
	if idx := strings.IndexByte(cleaned, '\n'); idx >= 0 {
		left := strings.TrimSpace(cleaned[:idx])
		right := strings.TrimSpace(strings.ReplaceAll(cleaned[idx+1:], "\n", " "))
		if left != "" && right != "" {
			return left, right, true
		}
		cleaned = strings.TrimSpace(strings.ReplaceAll(cleaned, "\n", " "))
	}
	for _, re := range []*regexp.Regexp{
		chapterTitleCNNumberRe,
		chapterTitleCNSpecialRe,
		chapterTitleENRe,
		chapterTitleBareNumRe,
	} {
		match := re.FindStringSubmatch(cleaned)
		if len(match) != 3 {
			continue
		}
		left := strings.TrimSpace(match[1])
		right := strings.TrimSpace(strings.TrimLeft(match[2], ":：、.-—–· \t\u3000"))
		if left != "" && right != "" {
			return left, right, true
		}
	}
	return "", "", false
}

func buildEPUBChapterHeadingHTML(title string) string {
	if num, name, ok := splitEPUBChapterTitle(title); ok {
		return fmt.Sprintf(
			`<h2 class="chapter-title"><span class="chapter-num">%s</span><br class="chapter-title-break"/><span class="chapter-name">%s</span></h2>`,
			escapeHTML(num),
			escapeHTML(name),
		)
	}
	return fmt.Sprintf(`<h2 class="chapter-title">%s</h2>`, escapeHTML(title))
}

func buildEPUBParagraphHTML(paragraph string) string {
	paragraph = strings.TrimSpace(normalizeExportInlineWhitespace(strings.ReplaceAll(paragraph, "\r\n", "\n")))
	if paragraph == "" {
		return ""
	}
	lines := strings.Split(paragraph, "\n")
	escaped := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		escaped = append(escaped, escapeHTML(line))
	}
	if len(escaped) == 0 {
		return ""
	}
	parts := make([]string, 0, len(escaped))
	for _, line := range escaped {
		parts = append(parts, `<p class="novel-paragraph">`+line+`</p>`)
	}
	return strings.Join(parts, "")
}

func normalizeExportInlineWhitespace(value string) string {
	replacer := strings.NewReplacer(
		"&nbsp;", " ",
		"&#160;", " ",
		"&#xa0;", " ",
		"\u00a0", " ",
	)
	value = replacer.Replace(value)
	value = strings.ReplaceAll(value, "\u00a0", " ")
	value = strings.ReplaceAll(value, "\u202f", " ")
	return value
}

func parseChapterBlocks(content string) []chapterBlock {
	parts := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n\n")
	blocks := make([]chapterBlock, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		paragraphLines := make([]string, 0)
		for _, line := range strings.Split(part, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if imageURL := parseImagePlaceholder(line); imageURL != "" {
				blocks = append(blocks, chapterBlock{ImageURL: imageURL})
				continue
			}
			inlineURLs := collectInlineImageURLs(line)
			for _, imageURL := range inlineURLs {
				blocks = append(blocks, chapterBlock{ImageURL: imageURL})
			}
			cleanedLine := strings.TrimSpace(stripInlineImageMarkup(line))
			if cleanedLine != "" {
				paragraphLines = append(paragraphLines, cleanedLine)
			}
		}
		if len(paragraphLines) > 0 {
			blocks = append(blocks, chapterBlock{Paragraph: strings.Join(paragraphLines, "\n")})
		}
	}
	return blocks
}

func collectInlineImageURLs(text string) []string {
	urls := make([]string, 0)
	seen := make(map[string]struct{})
	for _, match := range markdownImageRe.FindAllStringSubmatch(text, -1) {
		if len(match) == 2 {
			appendInlineImageURL(&urls, seen, match[1])
		}
	}
	for _, tag := range htmlImgTagRe.FindAllString(text, -1) {
		attrs := parseHTMLTagAttrs(tag)
		appendInlineImageURL(&urls, seen, firstNonEmptyValue(attrs, "data-original", "data-src", "data-lazy-src", "data-echo", "src"))
		if primary := firstNonEmptyValue(attrs, "srcset", "data-srcset"); primary != "" {
			appendInlineImageURL(&urls, seen, firstSrcsetURL(primary))
		}
	}
	return urls
}

func parseHTMLTagAttrs(tag string) map[string]string {
	attrs := make(map[string]string)
	for _, item := range htmlAttrDoubleQuotedRe.FindAllStringSubmatch(tag, -1) {
		if len(item) != 3 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(item[1]))
		if key == "" {
			continue
		}
		attrs[key] = item[2]
	}
	for _, item := range htmlAttrSingleQuotedRe.FindAllStringSubmatch(tag, -1) {
		if len(item) != 3 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(item[1]))
		if key == "" {
			continue
		}
		attrs[key] = item[2]
	}
	return attrs
}

func firstNonEmptyValue(values map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(values[strings.ToLower(key)]); value != "" {
			return value
		}
	}
	return ""
}

func appendInlineImageURL(urls *[]string, seen map[string]struct{}, raw string) {
	normalized := normalizeInlineImageURL(raw)
	if normalized == "" {
		return
	}
	if _, ok := seen[normalized]; ok {
		return
	}
	seen[normalized] = struct{}{}
	*urls = append(*urls, normalized)
}

func normalizeInlineImageURL(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	value = stdhtml.UnescapeString(value)
	value = strings.TrimSpace(strings.Trim(value, `"'`))
	if value == "" {
		return ""
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "data:") && !strings.HasPrefix(lower, "data:image/") {
		return ""
	}
	if strings.HasPrefix(lower, "javascript:") {
		return ""
	}
	return value
}

func isDataImageURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "data:image/")
}

func firstSrcsetURL(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	first := strings.SplitN(value, ",", 2)[0]
	first = strings.TrimSpace(first)
	if first == "" {
		return ""
	}
	parts := strings.Fields(first)
	if len(parts) == 0 {
		return ""
	}
	return parts[0]
}

func stripInlineImageMarkup(text string) string {
	text = markdownImageRe.ReplaceAllString(text, "")
	text = htmlImgTagRe.ReplaceAllString(text, "")
	return text
}

func parseImagePlaceholder(value string) string {
	match := chapterImageRe.FindStringSubmatch(strings.TrimSpace(value))
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

func newEPUBAssetFetcher(book *model.Book) *epubAssetFetcher {
	referer := ""
	aggressiveES := false
	if book != nil {
		switch strings.ToLower(strings.TrimSpace(book.Site)) {
		case "linovelib":
			referer = "https://www.linovelib.com/"
		case "esjzone":
			referer = esjExportReferer
			aggressiveES = true
		}
	}
	return &epubAssetFetcher{
		client:       &http.Client{Timeout: 45 * time.Second},
		byURL:        make(map[string]*epubAsset),
		inflight:     make(map[string]*assetFetchFuture),
		referer:      referer,
		aggressiveES: aggressiveES,
	}
}

func (f *epubAssetFetcher) Assets() []*epubAsset {
	return f.assets
}

func (f *epubAssetFetcher) ResolveImage(rawURL string) (*epubAsset, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, nil
	}

	f.mu.Lock()
	if asset, ok := f.byURL[rawURL]; ok {
		f.mu.Unlock()
		return asset, nil
	}
	if pending, ok := f.inflight[rawURL]; ok {
		f.mu.Unlock()
		<-pending.done
		return pending.asset, pending.err
	}
	future := &assetFetchFuture{done: make(chan struct{})}
	f.inflight[rawURL] = future
	f.mu.Unlock()

	data, mediaType, finalURL, err := downloadAsset(f.client, rawURL, f.referer)
	if err != nil {
		f.finishInflight(rawURL, nil, err)
		return nil, err
	}
	data, mediaType, err = transcodeRasterToJPEG(data, mediaType)
	if err != nil {
		f.finishInflight(rawURL, nil, err)
		return nil, err
	}
	data, mediaType, err = optimizeImageForEPUB(data, mediaType, f.aggressiveES)
	if err != nil {
		f.finishInflight(rawURL, nil, err)
		return nil, err
	}
	if mediaType != "image/jpeg" {
		err = fmt.Errorf("unsupported epub image media type: %s", mediaType)
		f.finishInflight(rawURL, nil, err)
		return nil, err
	}

	f.mu.Lock()
	f.counter++
	ext := assetExtension(mediaType, finalURL)
	asset := &epubAsset{
		ID:        fmt.Sprintf("image-%03d", f.counter),
		Href:      fmt.Sprintf("images/image-%03d%s", f.counter, ext),
		MediaType: assetMediaType(mediaType, ext),
		Data:      data,
	}
	f.byURL[rawURL] = asset
	f.assets = append(f.assets, asset)
	f.mu.Unlock()
	f.finishInflight(rawURL, asset, nil)
	return asset, nil
}

func (f *epubAssetFetcher) finishInflight(rawURL string, asset *epubAsset, err error) {
	f.mu.Lock()
	pending, ok := f.inflight[rawURL]
	if ok {
		pending.asset = asset
		pending.err = err
		delete(f.inflight, rawURL)
	}
	f.mu.Unlock()
	if ok {
		close(pending.done)
	}
}

func (f *epubAssetFetcher) PrefetchImages(urls []string, workers int) {
	prefetchImages(urls, workers, func(url string) { _, _ = f.ResolveImage(url) })
}

func prefetchImages(urls []string, workers int, fetch func(string)) {
	if len(urls) == 0 {
		return
	}
	if workers <= 0 {
		workers = 4
	}
	jobs := make(chan string)
	var wg sync.WaitGroup
	for range min(workers, 8, len(urls)) {
		wg.Go(func() {
			for url := range jobs {
				fetch(url)
			}
		})
	}
	for _, rawURL := range urls {
		jobs <- rawURL
	}
	close(jobs)
	wg.Wait()
}

func downloadAsset(client *http.Client, rawURL, referer string) ([]byte, string, string, error) {
	rawURL = normalizeAssetURL(rawURL, referer)
	if rawURL == "" {
		return nil, "", "", fmt.Errorf("empty asset url")
	}
	if isDataImageURL(rawURL) {
		data, mediaType, err := decodeDataImageURL(rawURL)
		return data, mediaType, rawURL, err
	}
	referers := buildDownloadRefererCandidates(rawURL, referer)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		for _, candidate := range referers {
			data, mediaType, finalURL, err := downloadAssetOnce(client, rawURL, candidate)
			if err == nil {
				return data, mediaType, finalURL, nil
			}
			lastErr = err
		}
		time.Sleep(time.Duration(120*(attempt+1)) * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to download asset: %s", rawURL)
	}
	return nil, "", rawURL, lastErr
}

func decodeDataImageURL(rawURL string) ([]byte, string, error) {
	header, payload, ok := strings.Cut(strings.TrimSpace(rawURL), ",")
	if !ok {
		return nil, "", fmt.Errorf("invalid data image url")
	}
	header = strings.TrimSpace(header)
	payload = strings.TrimSpace(payload)
	if !isDataImageURL(header) || payload == "" {
		return nil, "", fmt.Errorf("invalid data image url")
	}
	meta := strings.TrimPrefix(header, "data:")
	meta = strings.TrimPrefix(meta, "DATA:")
	parts := strings.Split(meta, ";")
	mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
	if !strings.HasPrefix(mediaType, "image/") {
		return nil, "", fmt.Errorf("unsupported data image media type: %s", mediaType)
	}
	isBase64 := false
	for _, part := range parts[1:] {
		if strings.EqualFold(strings.TrimSpace(part), "base64") {
			isBase64 = true
			break
		}
	}
	if !isBase64 {
		decoded, err := neturl.QueryUnescape(payload)
		if err != nil {
			return nil, "", err
		}
		return []byte(decoded), mediaType, nil
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", err
	}
	return data, mediaType, nil
}

func buildDownloadRefererCandidates(rawURL, referer string) []string {
	candidates := make([]string, 0, 4)
	push := func(value string) {
		value = strings.TrimSpace(value)
		for _, existing := range candidates {
			if existing == value {
				return
			}
		}
		candidates = append(candidates, value)
	}
	if strings.TrimSpace(referer) != "" {
		push(referer)
	}
	if parsed, err := neturl.Parse(rawURL); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		push(parsed.Scheme + "://" + parsed.Host + "/")
	}
	push("")
	return candidates
}

func downloadAssetOnce(client *http.Client, rawURL, referer string) ([]byte, string, string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", rawURL, err
	}
	req.Header.Set("User-Agent", defaultAssetUserAgent)
	req.Header.Set("Accept", "image/jpeg,image/png,image/webp,image/*,*/*;q=0.8")
	if strings.TrimSpace(referer) != "" {
		req.Header.Set("Referer", strings.TrimSpace(referer))
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", rawURL, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", rawURL, fmt.Errorf("http %d for %s", resp.StatusCode, rawURL)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", rawURL, err
	}
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	mediaType = sniffAssetMediaType(data, mediaType)
	data, mediaType, err = normalizeAssetData(data, mediaType, resp.Request.URL.String())
	if err != nil {
		return nil, "", rawURL, err
	}
	return data, mediaType, resp.Request.URL.String(), nil
}

func normalizeAssetURL(rawURL, referer string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if strings.HasPrefix(rawURL, "//") {
		return "https:" + rawURL
	}
	if strings.HasPrefix(rawURL, "http://") || strings.HasPrefix(rawURL, "https://") {
		return rawURL
	}
	if strings.HasPrefix(rawURL, "/") {
		if parsed, err := neturl.Parse(strings.TrimSpace(referer)); err == nil && parsed.Scheme != "" && parsed.Host != "" {
			return parsed.Scheme + "://" + parsed.Host + rawURL
		}
	}
	return rawURL
}

func sniffAssetMediaType(data []byte, mediaType string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType != "" && mediaType != "application/octet-stream" {
		return mediaType
	}
	if sniffed := strings.ToLower(strings.TrimSpace(http.DetectContentType(data))); strings.HasPrefix(sniffed, "image/") {
		return sniffed
	}
	if len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP" {
		return "image/webp"
	}
	return mediaType
}

func normalizeAssetData(data []byte, mediaType, rawURL string) ([]byte, string, error) {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !shouldTranscodeToPNG(mediaType, rawURL) {
		return data, mediaType, nil
	}

	img, err := xwebp.Decode(bytes.NewReader(data))
	if err != nil {
		// Keep original bytes when transcoding fails to avoid dropping chapter images.
		return data, mediaType, nil
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), "image/png", nil
}

func transcodeRasterToJPEG(data []byte, mediaType string) ([]byte, string, error) {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !strings.HasPrefix(mediaType, "image/") || mediaType == "image/svg+xml" {
		return data, mediaType, nil
	}
	img, err := decodeRasterImage(data, mediaType)
	if err != nil {
		return nil, "", err
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 88}); err != nil {
		return data, mediaType, nil
	}
	if out.Len() == 0 {
		return nil, "", fmt.Errorf("jpeg encode produced empty output")
	}
	return out.Bytes(), "image/jpeg", nil
}

func shouldTranscodeToPNG(mediaType, rawURL string) bool {
	if strings.EqualFold(strings.TrimSpace(mediaType), "image/webp") {
		return true
	}
	parsed, err := neturl.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.EqualFold(path.Ext(parsed.Path), ".webp")
}

func assetExtension(mediaType, rawURL string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "image/jpeg":
		return ".jpg"
	case "image/png", "image/gif", "image/webp", "image/avif", "image/svg+xml":
		return ".jpg"
	}
	if parsed, err := neturl.Parse(rawURL); err == nil {
		if ext := strings.ToLower(path.Ext(parsed.Path)); ext != "" {
			switch ext {
			case ".jpeg":
				return ".jpg"
			case ".webp", ".png", ".gif":
				return ".jpg"
			case ".jpg", ".svg":
				return ext
			}
			if mime.TypeByExtension(ext) != "" {
				return ext
			}
		}
	}
	return ".jpg"
}

func assetMediaType(mediaType, ext string) string {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "image/jpeg" || mediaType == "image/jpg" {
		return mediaType
	}
	_ = ext
	return "image/jpeg"
}

func optimizeImageForEPUB(data []byte, mediaType string, aggressiveES bool) ([]byte, string, error) {
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if !aggressiveES {
		return data, mediaType, nil
	}
	if !strings.HasPrefix(mediaType, "image/") || mediaType == "image/gif" || mediaType == "image/svg+xml" {
		return data, mediaType, nil
	}
	if len(data) < 450*1024 {
		return data, mediaType, nil
	}

	img, err := decodeRasterImage(data, mediaType)
	if err != nil {
		return data, mediaType, nil
	}

	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()
	if width <= 0 || height <= 0 {
		return data, mediaType, nil
	}

	const maxWidth = 1400
	target := img
	if width > maxWidth {
		ratio := float64(maxWidth) / float64(width)
		targetHeight := int(math.Round(float64(height) * ratio))
		if targetHeight < 1 {
			targetHeight = 1
		}
		rgba := image.NewRGBA(image.Rect(0, 0, maxWidth, targetHeight))
		xdraw.ApproxBiLinear.Scale(rgba, rgba.Bounds(), img, bounds, xdraw.Over, nil)
		target = rgba
	}

	var out bytes.Buffer
	if err := jpeg.Encode(&out, target, &jpeg.Options{Quality: 80}); err != nil {
		return data, mediaType, nil
	}
	if out.Len() >= len(data) {
		return data, mediaType, nil
	}
	return out.Bytes(), "image/jpeg", nil
}

func decodeRasterImage(data []byte, mediaType string) (image.Image, error) {
	switch mediaType {
	case "image/jpeg", "image/jpg":
		return jpeg.Decode(bytes.NewReader(data))
	case "image/png":
		return png.Decode(bytes.NewReader(data))
	case "image/webp":
		return xwebp.Decode(bytes.NewReader(data))
	default:
		img, _, err := image.Decode(bytes.NewReader(data))
		return img, err
	}
}

func writeZipFile(zw *zip.Writer, name string, data []byte) error {
	header := &zip.FileHeader{Name: name, Method: zip.Deflate}
	if name == "mimetype" {
		// OCF forbids extra fields here. A non-zero Modified would add
		// a UT timestamp, so use only the DOS epoch (1980-01-01).
		header.Method = zip.Store
		header.ModifiedDate = 1<<5 | 1
	} else {
		header.Modified = time.Now().UTC()
	}
	header.SetMode(0o644)
	w, err := zw.CreateHeader(header)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func writeZipDir(zw *zip.Writer, name string) error {
	if !strings.HasSuffix(name, "/") {
		name += "/"
	}
	header := &zip.FileHeader{Name: name, Method: zip.Store}
	header.SetMode(os.ModeDir | 0o755)
	header.Modified = time.Now().UTC()
	_, err := zw.CreateHeader(header)
	return err
}

func fallback(value, other string) string {
	if strings.TrimSpace(value) == "" {
		return other
	}
	return value
}

var unsafeFilenameChars = regexp.MustCompile(`[\\/:*?"<>|]+`)

func sanitize(value string) string {
	value = unsafeFilenameChars.ReplaceAllString(value, "_")
	value = strings.TrimSpace(value)
	if value == "" {
		return "book"
	}
	return value
}

func escapeHTML(value string) string {
	return template.HTMLEscapeString(value)
}

const containerXML = `<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`

const esjContentOPFTemplate = "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n" +
	"        <package xmlns=\"http://www.idpf.org/2007/opf\" unique-identifier=\"BookId\" version=\"3.0\">\n" +
	"          <metadata xmlns:dc=\"http://purl.org/dc/elements/1.1/\" xmlns:opf=\"http://www.idpf.org/2007/opf\">\n" +
	"            <dc:title>%s</dc:title>\n" +
	"            <dc:language>zh-CN</dc:language>\n" +
	"            <dc:identifier id=\"BookId\">%s</dc:identifier>\n" +
	"            <dc:creator>%s</dc:creator>\n" +
	"            <dc:date>%s</dc:date>\n" +
	"            <meta property=\"dcterms:modified\">%[4]s</meta>\n" +
	"            %s\n" +
	"          </metadata>\n" +
	"          <manifest>\n" +
	"            %s\n" +
	"          </manifest>\n" +
	"          <spine>\n" +
	"            %s\n" +
	"          </spine>\n" +
	"        </package>"

const esjNavTemplate = `<?xml version="1.0" encoding="utf-8"?>
        <html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="zh">
          <head><title>目录</title></head>
          <body>
            <nav epub:type="toc" id="toc">
              <h1>目录</h1>
              <ol>
        %s</ol></nav></body></html>`

const contentOPFTemplate = `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" unique-identifier="BookId" version="3.0">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="BookId">urn:uuid:%s</dc:identifier>
    <dc:title>%s</dc:title>
    <dc:creator>%s</dc:creator>
    <dc:language>zh-CN</dc:language>
    <dc:date>%s</dc:date>
    <meta property="dcterms:modified">%[4]s</meta>
    %s
  </metadata>
  <manifest>
    %s
  </manifest>
	<spine>
    %s
  </spine>
</package>`

const navTemplate = `<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<head><title>%s</title><link rel="stylesheet" type="text/css" href="styles.css"/></head>
<body>
  <nav epub:type="toc" id="toc">
    <h1>%s</h1>
    <ol>
      %s
    </ol>
  </nav>
</body>
</html>`

const esjEPUBParagraphCSS = `.novel-paragraph{margin:0;line-height:1.9;text-indent:2em;}.novel-paragraph + .novel-paragraph{margin-top:3.8em;}`

const defaultEPUBCSS = `body{font-family:Georgia,serif;line-height:1.9;margin:5%;}h1,h2{line-height:1.3;}article{page-break-after:always;}.chapter-title{line-height:1.4;margin:0 0 1.2em;}.chapter-num{display:block;font-size:0.8em;font-weight:normal;margin-bottom:0.25em;}.chapter-title-break{display:none;}.chapter-name{display:block;}.novel-paragraph{margin:0;line-height:1.9;text-indent:2em;}.novel-paragraph + .novel-paragraph{margin-top:3.8em;}.cover{margin-top:12%;text-align:center;}.cover-art,.illustration{margin:1.5em auto;text-align:center;text-indent:0;}.cover-art img,.illustration img{height:auto;max-width:100%;}.cover-art img{max-height:70vh;}.author{font-style:italic;}.book-description{margin:2em auto 0;max-width:36em;text-align:left;}.book-description h2{text-align:center;}`
