package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/site"
	"github.com/guohuiyuan/go-novel-dl/internal/store"
	"github.com/guohuiyuan/go-novel-dl/internal/ui"
)

func TestMergeExistingChaptersSkipsLegacyImagePlaceholder(t *testing.T) {
	target := &model.Book{
		Chapters: []model.Chapter{
			{ID: "1", Title: "chapter 1"},
			{ID: "2", Title: "chapter 2"},
		},
	}
	existing := &model.Book{
		Chapters: []model.Chapter{
			{ID: "1", Content: "normal content", Downloaded: true},
			{ID: "2", Content: "before\n\n[插图]\n\nafter", Downloaded: true},
		},
	}

	mergeExistingChapters("sfacg", target, existing)

	if target.Chapters[0].Content == "" || !target.Chapters[0].Downloaded {
		t.Fatalf("expected normal chapter to reuse cached content")
	}
	if target.Chapters[1].Content != "" || target.Chapters[1].Downloaded {
		t.Fatalf("expected legacy placeholder chapter to be re-fetched, got %+v", target.Chapters[1])
	}
}

func TestCanReuseChapterContentForSite_ESJStrictMode(t *testing.T) {
	if canReuseChapterContentForSite("esjzone", "短句") {
		t.Fatalf("expected short esj content to be re-fetched")
	}
	if !canReuseChapterContentForSite("esjzone", "这是一段足够长的正文内容，用于验证 esjzone 缓存复用阈值。") {
		t.Fatalf("expected long esj content to be reusable")
	}
	if !canReuseChapterContentForSite("sfacg", "短句") {
		t.Fatalf("expected non-esj site to keep previous reuse behavior")
	}
}

func TestCanReuseChapterContentForSite_FsshuMatchesDefaultBehavior(t *testing.T) {
	if !canReuseChapterContentForSite("fsshu", "normal content") {
		t.Fatalf("expected fsshu content to keep default reuse behavior")
	}
}

func TestBookHasUsableContent(t *testing.T) {
	tests := []struct {
		name string
		book *model.Book
		want bool
	}{
		{
			name: "nil book",
			book: nil,
			want: false,
		},
		{
			name: "placeholder only",
			book: &model.Book{Chapters: []model.Chapter{{ID: "1", Content: "[图片] https://x"}}},
			want: false,
		},
		{
			name: "has text content",
			book: &model.Book{Chapters: []model.Chapter{{ID: "1", Content: "第一段正文"}}},
			want: true,
		},
		{
			name: "invisible chars only",
			book: &model.Book{Chapters: []model.Chapter{{ID: "1", Content: "\u200b\u200c\ufeff"}}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := bookHasUsableContent(tc.book)
			if got != tc.want {
				t.Fatalf("bookHasUsableContent() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDownloadAppliesLocaleConversionAfterFetch(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.General.RawDataDir = tmp
	cfg.General.OutputDir = tmp
	cfg.General.CacheDir = tmp
	cfg.Sites["fake"] = config.SiteConfig{LocaleStyle: "simplified"}

	console := ui.NewConsole(strings.NewReader(""), io.Discard, io.Discard)
	runtime := NewRuntime(&cfg, console)
	registry := site.NewRegistry()
	registry.Register("fake", func(cfg config.ResolvedSiteConfig) site.Site {
		return fakeDownloadSite{locale: cfg.General.LocaleStyle}
	})
	runtime.Registry = registry

	results, err := runtime.Download(context.Background(), "fake", []model.BookRef{{BookID: "b1"}}, nil, true)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if len(results) != 1 || results[0].Book == nil || len(results[0].Book.Chapters) != 1 {
		t.Fatalf("unexpected download result: %+v", results)
	}
	chapter := results[0].Book.Chapters[0]
	if chapter.Title != "第一章 会长测试" {
		t.Fatalf("expected simplified chapter title, got %q", chapter.Title)
	}
	if chapter.Content != "这里是会长与冒险者。" {
		t.Fatalf("expected simplified chapter content, got %q", chapter.Content)
	}
}

func TestDownloadDisableCacheSkipsExistingRawChapters(t *testing.T) {
	tmp := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.General.RawDataDir = tmp
	cfg.General.OutputDir = tmp
	cfg.General.CacheDir = tmp
	cfg.General.DisableCache = true

	cached := &model.Book{
		Site:  "fake",
		ID:    "b1",
		Title: "cached",
		Chapters: []model.Chapter{{
			ID:         "1",
			Title:      "chapter",
			Content:    "bad cached content",
			Downloaded: true,
		}},
	}
	if err := store.NewLibrary(tmp).SaveBookStage("fake", "raw", cached); err != nil {
		t.Fatalf("seed cached book: %v", err)
	}

	console := ui.NewConsole(strings.NewReader(""), io.Discard, io.Discard)
	runtime := NewRuntime(&cfg, console)
	registry := site.NewRegistry()
	registry.Register("fake", func(cfg config.ResolvedSiteConfig) site.Site {
		return cacheTestSite{}
	})
	runtime.Registry = registry

	results, err := runtime.Download(context.Background(), "fake", []model.BookRef{{BookID: "b1"}}, nil, true)
	if err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if len(results) != 1 || len(results[0].Book.Chapters) != 1 {
		t.Fatalf("unexpected download result: %+v", results)
	}
	if got := results[0].Book.Chapters[0].Content; got != "fresh content" {
		t.Fatalf("expected fresh content when cache disabled, got %q", got)
	}
}

type fakeDownloadSite struct {
	locale string
}

func (s fakeDownloadSite) Key() string { return "fake" }

func (s fakeDownloadSite) DisplayName() string { return "fake" }

func (s fakeDownloadSite) Capabilities() site.Capabilities {
	return site.Capabilities{Download: true, Search: true}
}

func (s fakeDownloadSite) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	return &model.Book{
		Site:  "fake",
		ID:    ref.BookID,
		Title: "繁體標題",
		Chapters: []model.Chapter{{
			ID:    "1",
			Title: "第一章 會長測試",
		}},
	}, nil
}

func (s fakeDownloadSite) FetchChapter(ctx context.Context, bookID string, chapter model.Chapter) (model.Chapter, error) {
	chapter.Content = "這裡是會長與冒險者。"
	chapter.Downloaded = true
	return chapter, nil
}

func (s fakeDownloadSite) Download(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	return nil, nil
}

func (s fakeDownloadSite) Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error) {
	return nil, nil
}

func (s fakeDownloadSite) ResolveURL(rawURL string) (*site.ResolvedURL, bool) {
	return nil, false
}

type cacheTestSite struct{}

func (s cacheTestSite) Key() string { return "fake" }

func (s cacheTestSite) DisplayName() string { return "fake" }

func (s cacheTestSite) Capabilities() site.Capabilities {
	return site.Capabilities{Download: true, Search: true}
}

func (s cacheTestSite) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	return &model.Book{
		Site:  "fake",
		ID:    ref.BookID,
		Title: "fresh",
		Chapters: []model.Chapter{{
			ID:    "1",
			Title: "chapter",
		}},
	}, nil
}

func (s cacheTestSite) FetchChapter(ctx context.Context, bookID string, chapter model.Chapter) (model.Chapter, error) {
	chapter.Content = "fresh content"
	chapter.Downloaded = true
	return chapter, nil
}

func (s cacheTestSite) Download(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	return nil, nil
}

func (s cacheTestSite) Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error) {
	return nil, nil
}

func (s cacheTestSite) ResolveURL(rawURL string) (*site.ResolvedURL, bool) {
	return nil, false
}

func TestPruneLockedEmptyChapters(t *testing.T) {
	chapters := []model.Chapter{
		{ID: "1", Title: "免费章", Order: 1, Content: "正文", Downloaded: true},
		{ID: "2", Title: "付费章", Order: 2, Locked: true},
		{ID: "3", Title: "已购付费章", Order: 3, Locked: true, Content: "正文", Downloaded: true},
		{ID: "4", Title: "免费章二", Order: 4, Content: "正文", Downloaded: true},
	}

	kept, removed := pruneLockedEmptyChapters(chapters)
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if len(kept) != 3 || kept[1].ID != "3" || kept[2].ID != "4" {
		t.Fatalf("unexpected kept chapters: %+v", kept)
	}
	for idx, chapter := range kept {
		if chapter.Order != idx+1 {
			t.Fatalf("chapter order should be renumbered, got %d at index %d", chapter.Order, idx)
		}
	}

	allLocked := []model.Chapter{{ID: "1", Locked: true}, {ID: "2", Locked: true}}
	if got, removed := pruneLockedEmptyChapters(allLocked); removed != 0 || len(got) != 2 {
		t.Fatalf("all-locked catalog should be left untouched, got %+v removed=%d", got, removed)
	}
}

type cancelSite struct {
	fakeDownloadSite
	calls  atomic.Int32
	cancel context.CancelFunc
}

func (s *cancelSite) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	return &model.Book{ID: ref.BookID, Chapters: make([]model.Chapter, 500)}, nil
}
func (s *cancelSite) FetchChapter(ctx context.Context, id string, ch model.Chapter) (model.Chapter, error) {
	s.calls.Add(1)
	s.cancel()
	ch.Content = "partial"
	return ch, nil
}

func TestCancelDownloadStopsWorkBeforeSaving(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.General.RawDataDir = t.TempDir()
	cfg.General.Workers = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	source := &cancelSite{cancel: cancel}
	rt := NewRuntime(&cfg, ui.NewConsole(strings.NewReader(""), io.Discard, io.Discard))
	rt.Registry.Register("fake", func(config.ResolvedSiteConfig) site.Site { return source })
	_, err := rt.Download(ctx, "fake", []model.BookRef{{BookID: "1"}}, nil, true)
	if !errors.Is(err, context.Canceled) || source.calls.Load() != 1 {
		t.Fatalf("calls %d, error %v", source.calls.Load(), err)
	}
	if ok, err := rt.Library.BookCached("fake", "1"); ok || err != nil {
		t.Fatal("partial book saved", err)
	}
}

func TestLoadStoredBookValidatesOldBiquge345Cache(t *testing.T) {
	r := &Runtime{Library: store.NewLibrary(t.TempDir())}
	book := &model.Book{Site: "biquge345", ID: "1", Chapters: []model.Chapter{
		{ID: "1", Downloaded: true, Content: "读&amp;#x4b7e;。"},
		{ID: "2", Downloaded: true, Content: "章节错误,暂时看不了,可以先看下一章."},
	}}
	if err := r.Library.SaveBookStage(book.Site, "raw", book); err != nil {
		t.Fatal(err)
	}
	cached, _, err := r.LoadStoredBook(book.Site, book.ID, "raw")
	if err != nil {
		t.Fatal(err)
	}
	plan := &model.Book{Chapters: []model.Chapter{{ID: "1"}, {ID: "2"}}}
	mergeExistingChapters(book.Site, plan, cached)
	if plan.Chapters[0].Content != "读者。" || plan.Chapters[1].Downloaded || plan.Chapters[1].Content != "" {
		t.Fatalf("unexpected cached chapters: %+v", plan.Chapters)
	}
}
