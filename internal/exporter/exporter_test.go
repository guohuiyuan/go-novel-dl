package exporter

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

func readZipEntry(t *testing.T, r *zip.ReadCloser, name string) string {
	t.Helper()
	for _, file := range r.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open zip entry %s: %v", name, err)
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read zip entry %s: %v", name, err)
		}
		return string(body)
	}
	t.Fatalf("zip entry not found: %s", name)
	return ""
}

func tinyPNGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if err := enc.Encode(&buf, img); err != nil {
		t.Fatalf("encode tiny png: %v", err)
	}
	return buf.Bytes()
}

func TestEPUBExportCreatesValidArchive(t *testing.T) {
	service := New()
	book := &model.Book{
		Site:         "esjzone",
		ID:           "1660702902",
		Title:        "EPUB Test",
		Author:       "Tester",
		Description:  "Description",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters:     []model.Chapter{{ID: "1", Title: "Chapter 1", Content: "Hello world."}},
	}

	paths, err := service.Export(book, "esjzone", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("expected 1 exported file, got %d", len(paths))
	}

	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()
	if len(r.File) < 4 {
		t.Fatalf("expected multiple files in epub, got %d", len(r.File))
	}

	foundNav := false
	for _, file := range r.File {
		if file.Name == "OEBPS/nav.xhtml" {
			foundNav = true
		}
	}
	if !foundNav {
		t.Fatalf("nav.xhtml not found in epub")
	}

	if _, err := os.Stat(filepath.Dir(paths[0])); err != nil {
		t.Fatalf("output dir missing: %v", err)
	}
}

func TestDescriptionRenderingPreservesNewlines(t *testing.T) {
	book := &model.Book{
		Title:       "Render Test",
		Author:      "Tester",
		Description: "line1\nline2",
	}

	var buf bytes.Buffer
	if err := writeHTML(&buf, book); err != nil {
		t.Fatal(err)
	}
	htmlOutput := buf.String()
	if !strings.Contains(htmlOutput, "line1<br/>line2") {
		t.Fatalf("expected HTML description to preserve newlines, got: %s", htmlOutput)
	}

	coverPage := buildCoverPage(book.Title, book.Author, book.Description, "")
	if !strings.Contains(coverPage, "line1<br/>line2") {
		t.Fatalf("expected EPUB cover description to preserve newlines, got: %s", coverPage)
	}
}

func TestEPUBExportIncludesBookInfoPageForAllPaths(t *testing.T) {
	service := New()
	cases := []struct {
		name string
		site string
	}{
		{name: "standard", site: "linovelib"},
		{name: "esj", site: "esjzone"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := &model.Book{
				Site:         tc.site,
				ID:           "book-info-1",
				Title:        "Book Info Test",
				Author:       "Tester",
				Description:  "line1\nline2",
				DownloadedAt: time.Now().UTC(),
				UpdatedAt:    time.Now().UTC(),
				Chapters:     []model.Chapter{{ID: "1", Title: "Chapter 1", Content: "Hello world."}},
			}

			paths, err := service.Export(book, tc.site, config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
			if err != nil {
				t.Fatalf("export epub: %v", err)
			}

			r, err := zip.OpenReader(paths[0])
			if err != nil {
				t.Fatalf("open epub zip: %v", err)
			}
			defer r.Close()

			coverPage := readZipEntry(t, r, "OEBPS/cover.xhtml")
			if !strings.Contains(coverPage, "Book Info Test") {
				t.Fatalf("expected cover page to include title, got: %s", coverPage)
			}
			if !strings.Contains(coverPage, "Tester") {
				t.Fatalf("expected cover page to include author, got: %s", coverPage)
			}
			if !strings.Contains(coverPage, "line1<br/>line2") {
				t.Fatalf("expected cover page to include description, got: %s", coverPage)
			}

			nav := readZipEntry(t, r, "OEBPS/nav.xhtml")
			if !strings.Contains(nav, `href="cover.xhtml"`) {
				t.Fatalf("expected nav to include book info page, got: %s", nav)
			}

			mime := r.File[0]
			offset, err := mime.DataOffset()
			if err != nil || mime.Name != "mimetype" || mime.Method != zip.Store ||
				len(mime.Extra) != 0 || offset != 30+int64(len("mimetype")) {
				t.Fatalf("invalid EPUB mimetype header: offset=%d extra=%x err=%v", offset, mime.Extra, err)
			}
			opf := readZipEntry(t, r, "OEBPS/content.opf")
			const modifiedTag = "<meta property=\"dcterms:modified\">"
			_, tail, found := strings.Cut(opf, modifiedTag)
			stamp, _, _ := strings.Cut(tail, "</meta>")
			if _, err := time.Parse("2006-01-02T15:04:05Z", stamp); err != nil || !found || strings.Contains(tail, modifiedTag) {
				t.Fatalf("expected a single UTC modification date in %s", opf)
			}
			if !strings.Contains(opf, `id="book-info" href="cover.xhtml"`) {
				t.Fatalf("expected manifest to include book info page, got: %s", opf)
			}
			if !strings.Contains(opf, `idref="book-info"`) {
				t.Fatalf("expected spine to include book info page, got: %s", opf)
			}
		})
	}
}

func TestEPUBExportEmbedsChapterImages(t *testing.T) {
	pngBytes := tinyPNGBytes(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/image.file" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pngBytes)
	}))
	defer server.Close()

	service := New()
	book := &model.Book{
		Site:         "esjzone",
		ID:           "1755960125",
		Title:        "Illustration Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters: []model.Chapter{{
			ID:      "1",
			Title:   "Chapter 1",
			Content: "Paragraph 1\n\n[图片] " + server.URL + "/image.file\n\nParagraph 2",
		}},
	}

	paths, err := service.Export(book, "esjzone", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub with image: %v", err)
	}

	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()

	foundImage := false
	foundReference := false
	for _, file := range r.File {
		switch {
		case strings.HasPrefix(file.Name, "OEBPS/img_0_0") && strings.HasSuffix(file.Name, ".jpg"):
			foundImage = true
		case file.Name == "OEBPS/chap_1.xhtml":
			rc, err := file.Open()
			if err != nil {
				t.Fatalf("open chapter file: %v", err)
			}
			body, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("read chapter file: %v", err)
			}
			if strings.Contains(string(body), `img class="fr-fic fr-dib" src="img_0_0.jpg"`) {
				foundReference = true
			}
		}
	}
	if !foundImage {
		t.Fatalf("expected chapter image to be embedded into epub")
	}
	if !foundReference {
		t.Fatalf("expected chapter page to reference embedded image")
	}
}

func TestEPUBExportConvertsWebPImagesToJPEGForESJ(t *testing.T) {
	webpBytes, err := base64.StdEncoding.DecodeString("UklGRjwAAABXRUJQVlA4IDAAAADQAQCdASoCAAIAAUAmJaACdLoB+AADsAD+8ut//NgVzXPv9//S4P0uD9Lg/9KQAAA=")
	if err != nil {
		t.Fatalf("decode webp fixture: %v", err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/image.webp" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/webp")
		_, _ = w.Write(webpBytes)
	}))
	defer server.Close()

	service := New()
	book := &model.Book{
		Site:         "esjzone",
		ID:           "1755960125",
		Title:        "WebP Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters: []model.Chapter{{
			ID:      "1",
			Title:   "Chapter 1",
			Content: "Paragraph 1\n\n[\u56fe\u7247] " + server.URL + "/image.webp\n\nParagraph 2",
		}},
	}

	paths, err := service.Export(book, "esjzone", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub with webp image: %v", err)
	}

	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()

	foundJPG := false
	foundWebP := false
	foundReference := false
	for _, file := range r.File {
		switch {
		case strings.HasPrefix(file.Name, "OEBPS/img_0_0") && strings.HasSuffix(file.Name, ".jpg"):
			foundJPG = true
		case strings.HasPrefix(file.Name, "OEBPS/img_0_0") && strings.HasSuffix(file.Name, ".webp"):
			foundWebP = true
		case file.Name == "OEBPS/chap_1.xhtml":
			rc, err := file.Open()
			if err != nil {
				t.Fatalf("open chapter file: %v", err)
			}
			body, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("read chapter file: %v", err)
			}
			if strings.Contains(string(body), `img class="fr-fic fr-dib" src="img_0_0.jpg"`) {
				foundReference = true
			}
		}
	}
	if !foundJPG {
		t.Fatalf("expected webp source to be converted to jpg")
	}
	if foundWebP {
		t.Fatalf("expected epub to avoid embedded webp resources")
	}
	if !foundReference {
		t.Fatalf("expected chapter page to reference embedded jpg image")
	}
}

func TestEPUBExportEmbedsDataURIImages(t *testing.T) {
	imageB64 := base64.StdEncoding.EncodeToString(tinyPNGBytes(t))
	service := New()
	book := &model.Book{
		Site:         "ciweimao",
		ID:           "100445947",
		Title:        "Data URI Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters: []model.Chapter{{
			ID:      "1",
			Title:   "Image Chapter",
			Content: "![Image Chapter](data:image/png;base64," + imageB64 + ")",
		}},
	}

	paths, err := service.Export(book, "ciweimao", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub with data image: %v", err)
	}

	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()

	foundImage := false
	foundReference := false
	for _, file := range r.File {
		switch {
		case strings.HasPrefix(file.Name, "OEBPS/images/image-") && strings.HasSuffix(file.Name, ".jpg"):
			foundImage = true
		case file.Name == "OEBPS/chapter-001.xhtml":
			rc, err := file.Open()
			if err != nil {
				t.Fatalf("open chapter file: %v", err)
			}
			body, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("read chapter file: %v", err)
			}
			if strings.Contains(string(body), `src="images/image-001.jpg"`) {
				foundReference = true
			}
		}
	}
	if !foundImage {
		t.Fatalf("expected data uri image to be embedded")
	}
	if !foundReference {
		t.Fatalf("expected chapter page to reference embedded data uri image")
	}
}

func TestCollectInlineImageURLsSupportsLazyAttrsAndSrcset(t *testing.T) {
	line := `<p><img data-original="https://img.example/cover.jpg" data-src="https://img.example/a.jpg" srcset="https://img.example/b.jpg 1x, https://img.example/c.jpg 2x" /><img data-srcset="https://img.example/d.jpg 640w, https://img.example/e.jpg 1280w"></p>`
	urls := collectInlineImageURLs(line)

	want := map[string]struct{}{
		"https://img.example/cover.jpg": {},
		"https://img.example/b.jpg":     {},
		"https://img.example/d.jpg":     {},
	}
	if len(urls) != len(want) {
		t.Fatalf("unexpected image url count: got=%d urls=%v", len(urls), urls)
	}
	for _, item := range urls {
		if _, ok := want[item]; !ok {
			t.Fatalf("unexpected image url: %s", item)
		}
	}
}

func TestEPUBExportZipEntriesHaveValidModifiedTime(t *testing.T) {
	service := New()
	book := &model.Book{
		Site:         "esjzone",
		ID:           "time-check-1",
		Title:        "Timestamp Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters:     []model.Chapter{{ID: "1", Title: "Chapter 1", Content: "Hello."}},
	}

	paths, err := service.Export(book, "esjzone", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub: %v", err)
	}
	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()

	for _, file := range r.File {
		if file.Modified.Year() < 1980 {
			t.Fatalf("entry %s has invalid modified time: %v", file.Name, file.Modified)
		}
	}
}

func TestEPUBExportPreservesParagraphBreaksForAllSites(t *testing.T) {
	t.Skip("covered by ASCII fixture test")
	service := New()
	book := &model.Book{
		Site:         "linovelib",
		ID:           "paragraph-check-1",
		Title:        "Paragraph Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters: []model.Chapter{{
			ID:      "1",
			Title:   "Chapter 1",
			Content: "第一段第一行\n第一段第二行\n\n第二段内容",
		}},
	}

	paths, err := service.Export(book, "linovelib", config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
	if err != nil {
		t.Fatalf("export epub: %v", err)
	}

	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub zip: %v", err)
	}
	defer r.Close()

	chapterFound := false
	for _, file := range r.File {
		if file.Name != "OEBPS/chapter-001.xhtml" {
			continue
		}
		chapterFound = true
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open chapter file: %v", err)
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatalf("read chapter file: %v", err)
		}
		text := string(body)
		if strings.Contains(text, "&nbsp;") {
			t.Fatalf("expected epub output to avoid nbsp entities, got: %s", text)
		}
		if !strings.Contains(text, "<p class=\"novel-paragraph novel-paragraph-first\">第一段第一行</p>") {
			t.Fatalf("expected first paragraph without indent, got: %s", text)
		}
		if !strings.Contains(text, "<p class=\"novel-paragraph\">第一段第二行</p>") {
			t.Fatalf("expected source line break to become paragraph split, got: %s", text)
		}
		if !strings.Contains(text, "<p class=\"novel-paragraph\">第二段内容</p>") {
			t.Fatalf("expected second paragraph to render as standalone block, got: %s", text)
		}
	}

	if !chapterFound {
		t.Fatalf("chapter-001.xhtml not found in epub")
	}
}

func TestTXTExportPreservesReasonableParagraphSpacing(t *testing.T) {
	t.Skip("covered by ASCII fixture test")
	service := New()
	book := &model.Book{
		Site:         "linovelib",
		ID:           "txt-spacing-1",
		Title:        "TXT Spacing Test",
		Author:       "Tester",
		DownloadedAt: time.Now().UTC(),
		UpdatedAt:    time.Now().UTC(),
		Chapters: []model.Chapter{{
			ID:    "1",
			Title: "Chapter 1",
			Content: "第一段第一行\n第一段第二行\n\n" +
				"[图片] https://img.example/a.jpg\n\n" +
				"第二段内容",
		}},
	}

	paths, err := service.Export(book, "linovelib", config.DefaultConfig().General.Output, t.TempDir(), []string{"txt"})
	if err != nil {
		t.Fatalf("export txt: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("expected 1 exported file, got %d", len(paths))
	}

	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatalf("read exported txt: %v", err)
	}
	text := string(raw)

	wantFragment := "# Chapter 1\n\n第一段第一行\n\n\n    第一段第二行\n\n\n[图片] https://img.example/a.jpg\n\n\n    第二段内容"
	if !strings.Contains(text, wantFragment) {
		t.Fatalf("unexpected txt layout, got: %s", text)
	}
	if strings.Contains(text, "&nbsp;") {
		t.Fatalf("expected txt output to avoid nbsp entities, got: %s", text)
	}
}

func TestEPUBExportAppendsCustomCSS(t *testing.T) {
	service := New()
	dir := t.TempDir()
	cssFile := filepath.Join(dir, "custom.css")
	if err := os.WriteFile(cssFile, []byte(".from-file{color:red;}"), 0o644); err != nil {
		t.Fatalf("write css file: %v", err)
	}

	output := config.DefaultConfig().General.Output
	output.EPUBCSSFile = cssFile
	output.EPUBCSS = ".inline{color:blue;}"
	book := &model.Book{
		Site:     "linovelib",
		ID:       "css-test",
		Title:    "CSS Test",
		Author:   "Tester",
		Chapters: []model.Chapter{{ID: "1", Title: "Chapter 1", Content: "Hello."}},
	}
	paths, err := service.Export(book, "linovelib", output, dir, []string{"epub"})
	if err != nil {
		t.Fatalf("export epub: %v", err)
	}
	if len(paths) != 1 {
		t.Fatalf("expected one exported file, got %d", len(paths))
	}
	r, err := zip.OpenReader(paths[0])
	if err != nil {
		t.Fatalf("open epub: %v", err)
	}
	defer r.Close()
	styles := readZipEntry(t, r, "OEBPS/styles.css")
	if !strings.Contains(styles, "body{font-family") {
		t.Fatalf("expected built-in styles to remain, got: %s", styles)
	}
	fileIndex := strings.Index(styles, ".from-file{color:red;}")
	inlineIndex := strings.Index(styles, ".inline{color:blue;}")
	if fileIndex < 0 || inlineIndex < 0 {
		t.Fatalf("expected custom css in stylesheet, got: %s", styles)
	}
	if inlineIndex < fileIndex {
		t.Fatalf("inline css should come after file css, got: %s", styles)
	}
}

func TestEPUBExportReportsMissingCustomCSSFile(t *testing.T) {
	service := New()
	output := config.DefaultConfig().General.Output
	output.EPUBCSSFile = filepath.Join(t.TempDir(), "missing.css")
	book := &model.Book{
		Site:     "linovelib",
		ID:       "css-missing",
		Title:    "CSS Missing",
		Author:   "Tester",
		Chapters: []model.Chapter{{ID: "1", Title: "Chapter 1", Content: "Hello."}},
	}
	_, err := service.Export(book, "linovelib", output, t.TempDir(), []string{"epub"})
	if err == nil || !strings.Contains(err.Error(), "epub css file") {
		t.Fatalf("expected missing css file error, got: %v", err)
	}
}

func TestSplitEPUBChapterTitle(t *testing.T) {
	cases := []struct {
		title    string
		wantNum  string
		wantName string
		wantOK   bool
	}{
		{title: "第三章 抽旱烟，挂帘子", wantNum: "第三章", wantName: "抽旱烟，挂帘子", wantOK: true},
		{title: "第123章：初入江湖", wantNum: "第123章", wantName: "初入江湖", wantOK: true},
		{title: "第一卷 第十章 终局", wantNum: "第一卷 第十章", wantName: "终局", wantOK: true},
		{title: "第12章（上） 激战", wantNum: "第12章（上）", wantName: "激战", wantOK: true},
		{title: "番外一 日常", wantNum: "番外一", wantName: "日常", wantOK: true},
		{title: "序章 命运的开端", wantNum: "序章", wantName: "命运的开端", wantOK: true},
		{title: "Chapter 12: The Storm", wantNum: "Chapter 12", wantName: "The Storm", wantOK: true},
		{title: "001 开篇", wantNum: "001", wantName: "开篇", wantOK: true},
		{title: "第三章", wantOK: false},
		{title: "Chapter 1", wantOK: false},
		{title: "第一章的秘密", wantOK: false},
		{title: "抽旱烟，挂帘子", wantOK: false},
	}

	for _, tc := range cases {
		num, name, ok := splitEPUBChapterTitle(tc.title)
		if ok != tc.wantOK || num != tc.wantNum || name != tc.wantName {
			t.Errorf("splitEPUBChapterTitle(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.title, num, name, ok, tc.wantNum, tc.wantName, tc.wantOK)
		}
	}
}

func TestEPUBExportSplitsChapterTitleIntoNumberAndName(t *testing.T) {
	service := New()
	cases := []struct {
		name        string
		site        string
		chapterFile string
	}{
		{name: "standard", site: "linovelib", chapterFile: "OEBPS/chapter-001.xhtml"},
		{name: "esj", site: "esjzone", chapterFile: "OEBPS/chap_1.xhtml"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			book := &model.Book{
				Site:   tc.site,
				ID:     "title-split-1",
				Title:  "成尊",
				Author: "Tester",
				Chapters: []model.Chapter{
					{ID: "1", Title: "第三章 抽旱烟，挂帘子", Content: "正文第一段。"},
					{ID: "2", Title: "后记", Content: "正文第二段。"},
				},
			}

			paths, err := service.Export(book, tc.site, config.DefaultConfig().General.Output, t.TempDir(), []string{"epub"})
			if err != nil {
				t.Fatalf("export epub: %v", err)
			}

			r, err := zip.OpenReader(paths[0])
			if err != nil {
				t.Fatalf("open epub: %v", err)
			}
			defer r.Close()

			chap1 := readZipEntry(t, r, tc.chapterFile)
			wantHeading := `<h2 class="chapter-title"><span class="chapter-num">第三章</span><br class="chapter-title-break"/><span class="chapter-name">抽旱烟，挂帘子</span></h2>`
			if !strings.Contains(chap1, wantHeading) {
				t.Fatalf("expected split chapter heading %s, got: %s", wantHeading, chap1)
			}
			if !strings.Contains(chap1, `href="styles.css"`) {
				t.Fatalf("expected chapter page to link styles.css, got: %s", chap1)
			}

			nav := readZipEntry(t, r, "OEBPS/nav.xhtml")
			if !strings.Contains(nav, `第三章 抽旱烟，挂帘子</a>`) {
				t.Fatalf("expected nav toc to keep full single-line title, got: %s", nav)
			}

			styles := readZipEntry(t, r, "OEBPS/styles.css")
			for _, needle := range []string{`.chapter-title{`, `.chapter-num{`, `.chapter-title-break{display:none;}`, `.chapter-name{`} {
				if !strings.Contains(styles, needle) {
					t.Fatalf("expected styles.css to contain %s, got: %s", needle, styles)
				}
			}
		})
	}
}

func TestBiquge345MissingChapterMarkerIsExportOnly(t *testing.T) {
	book := &model.Book{Site: "biquge345", ID: "1", Chapters: []model.Chapter{{ID: "1", Title: "Missing"}}}
	for _, mark := range []bool{true, false} {
		cfg := config.DefaultConfig().General.Output
		cfg.RenderMissingChapter = mark
		paths, err := New().Export(book, book.Site, cfg, t.TempDir(), []string{"txt"})
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(paths[0])
		if err != nil || strings.Contains(string(data), "本章正文暂缺") != mark || book.Chapters[0].Content != "" {
			t.Fatalf("mark=%v got %s err=%v", mark, data, err)
		}
	}
}
