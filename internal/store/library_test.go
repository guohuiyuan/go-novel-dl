package store

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

func TestLibraryUsesSQLiteForChapters(t *testing.T) {
	base := t.TempDir()
	library := NewLibrary(base)
	now := time.Now().UTC().Round(time.Second)
	book := &model.Book{
		Site:         "esjzone",
		ID:           "1660702902",
		Title:        "Test Book",
		Author:       "Tester",
		DownloadedAt: now,
		UpdatedAt:    now,
		Chapters:     []model.Chapter{{ID: "1", Title: "One", Content: "Alpha", Order: 1, Volume: "Vol1", Downloaded: true}, {ID: "2", Title: "Two", Content: "Beta", Order: 2, Volume: "Vol1", Downloaded: true}},
	}

	if err := library.SaveBookStage("esjzone", "raw", book); err != nil {
		t.Fatalf("save book: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "esjzone", "1660702902", "chapters.raw.sqlite")); err != nil {
		t.Fatalf("sqlite file missing: %v", err)
	}

	loaded, stage, err := library.LoadBook("esjzone", "1660702902", "raw")
	if err != nil {
		t.Fatalf("load book: %v", err)
	}
	if stage != "raw" || len(loaded.Chapters) != 2 || loaded.Chapters[1].Content != "Beta" {
		t.Fatalf("unexpected loaded book: stage=%s chapters=%+v", stage, loaded.Chapters)
	}
}

func TestLibraryBookCached(t *testing.T) {
	base := t.TempDir()
	library := NewLibrary(base)
	now := time.Now().UTC().Round(time.Second)
	book := &model.Book{
		Site:         "esjzone",
		ID:           "001",
		Title:        "Test Book",
		Author:       "Tester",
		DownloadedAt: now,
		UpdatedAt:    now,
		Chapters:     []model.Chapter{{ID: "1", Title: "One", Content: "Alpha", Order: 1, Downloaded: true}},
	}

	if cached, err := library.BookCached("esjzone", "001"); err != nil || cached {
		t.Fatalf("expected not cached before save, got cached=%v err=%v", cached, err)
	}
	if err := library.SaveBookStage("esjzone", "raw", book); err != nil {
		t.Fatalf("save book: %v", err)
	}
	if cached, err := library.BookCached("esjzone", "001"); err != nil || !cached {
		t.Fatalf("expected cached after save, got cached=%v err=%v", cached, err)
	}
	if cached, err := library.BookCached("esjzone", "missing"); err != nil || cached {
		t.Fatalf("expected not cached for missing book, got cached=%v err=%v", cached, err)
	}
}

func TestFailedBatchPreservesBook(t *testing.T) {
	l := NewLibrary(t.TempDir())
	b := &model.Book{Site: "s", ID: "book", Title: "first", Chapters: []model.Chapter{{ID: "a", Content: "original"}}}
	if err := l.SaveBookStage("s", "raw", b); err != nil {
		t.Fatal(err)
	}
	b.Title = "replacement"
	b.Chapters = make([]model.Chapter, 91)
	for i := range b.Chapters {
		b.Chapters[i] = model.Chapter{ID: strconv.Itoa(i), Order: i + 1, Content: "next"}
	}
	b.Chapters[90] = b.Chapters[0]
	if err := l.SaveBookStage("s", "raw", b); err == nil {
		t.Fatal("duplicate key should reject second batch")
	}
	got, _, err := l.LoadBook("s", "book", "")
	if err != nil || got.Title != "first" || len(got.Chapters) != 1 || got.Chapters[0].Content != "original" {
		t.Fatalf("old version lost: %+v %v", got, err)
	}
}

func TestChapterLookupAndPage(t *testing.T) {
	l := NewLibrary(t.TempDir())
	b := &model.Book{Site: "s", ID: "b", Chapters: []model.Chapter{
		{ID: "a", Title: "same", URL: "/1", Content: "first"},
		{ID: "b", Title: "same", URL: "/2", Content: "\u3000"},
		{ID: "c", Title: "same", URL: "/3", Content: "third"},
	}}
	if err := l.SaveBookStage("s", "raw", b); err != nil {
		t.Fatal(err)
	}
	for _, q := range []model.Chapter{{ID: "c", URL: "/1", Title: "same"}, {ID: "b", URL: "/3", Title: "same"}, {ID: "missing", URL: "/3", Title: "same"}} {
		got, err := l.LookupChapter("s", "b", q)
		if err != nil || got.ID != "c" {
			t.Errorf("query %+v returned %+v %v", q, got, err)
		}
	}
	page, n, err := l.LoadBookPage("s", "b", math.MaxInt, 2)
	if err != nil || n != 3 || len(page.Chapters) != 1 || page.Chapters[0].ID != "c" {
		t.Fatalf("last page %+v total %d err %v", page, n, err)
	}
}

func TestCleanupPreservesUnselectedData(t *testing.T) {
	l := NewLibrary(t.TempDir())
	b := &model.Book{Site: "s", ID: "1", Chapters: []model.Chapter{{ID: "a", Content: "text"}}}
	for _, stage := range []string{"raw", "cleaner"} {
		if err := l.SaveBookStage("s", stage, b); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.RemoveBook("s", "1", "cleaner", false, false, true, false); err != nil {
		t.Fatal(err)
	}
	if stage, err := l.LatestStage("s", "1"); stage != "cleaner" || err != nil {
		t.Fatal(stage, err)
	}
	for _, stage := range []string{"cleaner", "raw"} {
		if err := l.RemoveBook("s", "1", stage, true, false, false, false); err != nil {
			t.Fatal(err)
		}
		if cached, err := l.BookCached("s", "1"); err != nil || cached != (stage == "cleaner") {
			t.Fatal(stage, cached, err)
		}
	}
	if _, err := os.Stat(l.infoPath("s", "1", "raw")); err != nil {
		t.Fatal(err)
	}
}

func TestRejectInvalidLibraryKeys(t *testing.T) {
	l := NewLibrary(filepath.Join(t.TempDir(), "raw"))
	for _, key := range []string{".", "..", " .. ", "..."} {
		if err := l.RemoveAll(key); err == nil {
			t.Errorf("accepted site %q", key)
		}
		if err := l.RemoveBook("site", key, "", false, false, false, true); err == nil {
			t.Errorf("accepted id %q", key)
		}
	}
}

func TestImportBookPreservesCompoundID(t *testing.T) {
	lib := NewLibrary(t.TempDir())
	book := &model.Book{Site: "buguxs", ID: "12/34", Chapters: []model.Chapter{{ID: "1", Content: "正文"}}}
	if err := lib.ImportBook(book, false); err != nil {
		t.Fatal(err)
	}
	alias := *book
	alias.ID = "12_34"
	if err := lib.ImportBook(&alias, true); err != os.ErrInvalid {
		t.Fatalf("unexpected collision result: %v", err)
	}
	got, _, err := lib.LoadBook(book.Site, book.ID, "")
	if err != nil || got.ID != book.ID {
		t.Fatalf("compound id lost: %+v %v", got, err)
	}
}

func TestConcurrentStageWriters(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for _, stage := range []string{"raw", "cleaner", "extra"} {
		wg.Go(func() {
			b := &model.Book{Site: "s", ID: "1", Title: stage, Chapters: []model.Chapter{{ID: "a", Content: stage}}}
			if err := NewLibrary(dir).SaveBookStage("s", stage, b); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	l := NewLibrary(dir)
	state, err := l.LoadPipeline("s", "1")
	if err != nil || len(state.Stages) != 3 {
		t.Fatalf("lost stage: %+v %v", state, err)
	}
	book, stage, err := l.LoadBook("s", "1", "latest")
	if err != nil || book.Title != stage || book.Chapters[0].Content != stage {
		t.Fatalf("inconsistent stage: %+v %v", book, err)
	}
}
