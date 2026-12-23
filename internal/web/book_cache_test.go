package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/store"
)

func cacheRequest(t *testing.T, handler http.Handler, path, contentType string, body []byte, want int) []byte {
	t.Helper()
	method := http.MethodPost
	if body == nil {
		method = http.MethodGet
	}
	req := httptest.NewRequest(method, RoutePrefix+"/api/"+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	if resp.Code != want {
		t.Fatalf("%s: got %d, want %d: %s", path, resp.Code, want, resp.Body)
	}
	return resp.Body.Bytes()
}

func TestBookCacheTransfer(t *testing.T) {
	t.Setenv("NOVEL_DL_SITE_DB", ":memory:")
	var plans, fetches int32
	options := testServiceOptions{downloadPlanCalls: &plans, fetchChapterCalls: &fetches}
	pc := newTestServiceWithOptions(options)
	pc.Runtime.Library = store.NewLibrary(t.TempDir())
	pc.Config.General.OutputDir = t.TempDir()
	exporter := newRouter(pc)
	book := &model.Book{
		Site: "esjzone", ID: "transfer18", Title: "书名/测试", Author: "作者",
		Chapters: []model.Chapter{
			{ID: "one", Title: "第一章", Volume: "上卷", Content: "本地正文\n第二段"},
			{ID: "two", Title: "第二章"},
		},
	}
	req := []byte(`{"site":"esjzone","book_id":"transfer18"}`)
	cacheRequest(t, exporter, "books/cache/export", "application/json", req, 404)
	if err := pc.Runtime.Library.SaveBookStage(book.Site, "raw", book); err != nil {
		t.Fatal(err)
	}
	data := cacheRequest(t, exporter, "books/cache/export", "application/json", req, 200)
	var result struct{ Path string }
	if err := json.Unmarshal(data, &result); err != nil || filepath.Dir(result.Path) != pc.Config.General.OutputDir || !strings.HasSuffix(result.Path, cacheSuffix) {
		t.Fatalf("bad export: %s", data)
	}
	pkg := cacheRequest(t, exporter, "download-file?path="+url.QueryEscape(result.Path), "", nil, 200)

	phone := newTestServiceWithOptions(options)
	phone.Runtime.Library = store.NewLibrary(t.TempDir())
	importer := newRouter(phone)
	_, _, err := config.UpdateBookshelfProgress(config.BookshelfProgressInput{Site: book.Site, BookID: book.ID, ChapterID: "one", Page: 7})
	if err != nil {
		t.Fatal(err)
	}
	const binary = "application/octet-stream"
	cacheRequest(t, importer, "books/cache/import", binary, pkg, 200)
	item, ok, err := config.FindBookshelfBook(book.Site, book.ID)
	if err != nil || !ok || item.Implicit || item.LastReadPage != 7 || item.TotalChapters != 2 || item.CachedChapters != 1 {
		t.Fatalf("bad shelf: %+v %v", item, err)
	}
	q := "?site=esjzone&book_id=transfer18&local=1"
	detail := cacheRequest(t, importer, "books/detail"+q+"&catalog_only=1", "", nil, 200)
	if !bytes.Contains(detail, []byte("上卷")) || !bytes.Contains(detail, []byte("第二章")) {
		t.Fatalf("missing catalog: %s", detail)
	}
	chapter := cacheRequest(t, importer, "chapter-content"+q+"&chapter_id=one", "", nil, 200)
	if !bytes.Contains(chapter, []byte("本地正文")) {
		t.Fatalf("bad chapter: %s", chapter)
	}
	cacheRequest(t, importer, "chapter-content"+q+"&chapter_id=two", "", nil, 404)
	if plans != 0 || fetches != 0 {
		t.Fatalf("unexpected network calls: %d/%d", plans, fetches)
	}

	book.Chapters[0].Content = "新正文"
	var changed bytes.Buffer
	if err := writeBookCache(&changed, book); err != nil {
		t.Fatal(err)
	}
	cacheRequest(t, importer, "books/cache/import", binary, changed.Bytes(), 409)
	cacheRequest(t, importer, "books/cache/import?replace_site=esjzone&replace_id=other", binary, changed.Bytes(), 409)
	check := func(want string) {
		t.Helper()
		stored, _, err := phone.Runtime.Library.LoadBook(book.Site, book.ID, "")
		if err != nil || stored.Chapters[0].Content != want {
			t.Fatalf("expected %q, got %+v, %v", want, stored, err)
		}
	}
	check("本地正文\n第二段")
	replace := "books/cache/import?replace_site=esjzone&replace_id=transfer18"
	cacheRequest(t, importer, replace, binary, changed.Bytes(), 200)
	check("新正文")
	cacheRequest(t, importer, replace, binary, pkg[:len(pkg)-1], 400)
	check("新正文")
}

func TestBookCacheRejectsInvalidData(t *testing.T) {
	service := newTestService()
	root := t.TempDir()
	service.Runtime.Library = store.NewLibrary(root)
	router := newRouter(service)
	const path = "books/cache/import"
	cacheRequest(t, router, path, "text/plain", []byte("not a package"), 415)
	cacheRequest(t, router, path, "application/octet-stream", []byte("not a package"), 400)
	for _, tc := range []struct{ site, id, body string }{
		{"unknown", "1", "text"},
		{"esjzone", "../bad", "text"},
		{"esjzone", "..\\bad", "text"},
		{"esjzone", "1", "  "},
	} {
		book := &model.Book{Site: tc.site, ID: tc.id, Chapters: []model.Chapter{{ID: "1", Content: tc.body}}}
		var buf bytes.Buffer
		if err := writeBookCache(&buf, book); err != nil {
			t.Fatal(err)
		}
		cacheRequest(t, router, path, "application/octet-stream", buf.Bytes(), 400)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) > 0 {
		t.Fatalf("unexpected cache files: %v %v", entries, err)
	}
}
