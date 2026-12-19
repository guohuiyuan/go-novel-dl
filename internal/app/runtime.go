package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/exporter"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/pipeline"
	"github.com/guohuiyuan/go-novel-dl/internal/progress"
	"github.com/guohuiyuan/go-novel-dl/internal/site"
	"github.com/guohuiyuan/go-novel-dl/internal/state"
	"github.com/guohuiyuan/go-novel-dl/internal/store"
	"github.com/guohuiyuan/go-novel-dl/internal/textconv"
	"github.com/guohuiyuan/go-novel-dl/internal/ui"
)

const AppName = "go-novel-dl"

type Runtime struct {
	Config   *config.Config
	Console  *ui.Console
	Registry *site.Registry
	Library  *store.Library
	Pipeline *pipeline.Runner
	Exporter *exporter.Service
	State    *state.Manager
	Progress progress.DownloadReporter
}

type DownloadResult struct {
	Book      *model.Book
	Stage     string
	Exported  []string
	Processed *model.Book
}

func NewRuntime(cfg *config.Config, console *ui.Console) *Runtime {
	return &Runtime{
		Config:   cfg,
		Console:  console,
		Registry: site.NewDefaultRegistry(),
		Library:  store.NewLibrary(cfg.General.RawDataDir),
		Pipeline: pipeline.New(),
		Exporter: exporter.New(),
		State:    state.NewManager(AppName),
		Progress: progress.NullReporter{},
	}
}

func LoadOrInitConfig(console *ui.Console, explicitPath string) (*config.Config, string, error) {
	cfg, path, err := config.Load(explicitPath)
	if err == nil {
		return cfg, path, nil
	}

	if errors.Is(err, os.ErrNotExist) {
		target := explicitPath
		if target == "" {
			target = config.DefaultConfigFilename
		}

		absPath, absErr := filepath.Abs(target)
		if absErr != nil {
			absPath = target
		}
		console.Warnf("未找到配置数据库，正在初始化：%s", absPath)

		if err := config.WriteDefault(target, false); err != nil {
			return nil, "", err
		}
		console.Successf("已完成默认配置初始化：%s", absPath)
		return config.Load(target)
	}

	return nil, "", err
}

func (r *Runtime) Download(ctx context.Context, siteKey string, books []model.BookRef, formats []string, skipExport bool) ([]DownloadResult, error) {
	resolved := r.Config.ResolveSiteConfig(siteKey)
	if len(books) == 0 {
		books = resolved.BookIDs
	}
	if len(books) == 0 {
		return nil, fmt.Errorf("渠道 %s 没有提供书籍 ID", siteKey)
	}

	client, err := r.Registry.Build(siteKey, resolved)
	if err != nil {
		return nil, err
	}

	if resolved.General.LoginRequired && resolved.Cookie == "" && resolved.Username == "" {
		r.Console.Warnf("渠道 %s 标记为需要登录，但当前未提供登录信息，将继续按占位适配流程执行", siteKey)
	}

	results := make([]DownloadResult, 0, len(books))
	for _, ref := range books {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		var existing *model.Book
		if shouldReuseChapterCache(resolved.General) {
			existing, _, err = r.LoadStoredBook(siteKey, ref.BookID, "raw")
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return results, err
			}
		}

		book, err := client.DownloadPlan(ctx, ref)
		if err != nil {
			return results, err
		}
		if book == nil {
			return results, fmt.Errorf("渠道 %s 返回空书籍", siteKey)
		}
		if existing != nil {
			mergeExistingChapters(siteKey, book, existing)
		}
		book = textconv.NormalizeBookLocale(book, resolved.General.LocaleStyle)
		r.Progress.OnBookStart(siteKey, ref.BookID, book.Title, len(book.Chapters))
		processedChapters := 0
		succeeded := 0

		workerCount := resolved.General.Workers
		if workerCount <= 0 {
			workerCount = 4
		}

		// 付费/受限章节只在拿到了购买权限（Cookie 或显式 fetch_inaccessible）时才尝试，
		// 否则服务端只会返回试读片段，写进下载结果反而污染正文。
		includeLocked := resolved.General.FetchInaccessible || strings.TrimSpace(resolved.Cookie) != ""
		pending := make([]int, 0, len(book.Chapters))
		for idx, chapter := range book.Chapters {
			if chapter.Downloaded && strings.TrimSpace(chapter.Content) != "" {
				processedChapters++
				succeeded++
				r.Progress.OnBookProgress(processedChapters, len(book.Chapters), chapter.Title)
				continue
			}
			if chapter.Locked && !includeLocked {
				r.Console.Warnf("跳过付费章节 %s: 未购买只能在阅读页看试读片段", chapter.Title)
				processedChapters++
				r.Progress.OnBookProgress(processedChapters, len(book.Chapters), "[付费] "+chapter.Title)
				continue
			}
			pending = append(pending, idx)
		}

		if len(pending) > 0 {
			var wg sync.WaitGroup
			var next atomic.Int64
			var mu sync.Mutex
			failedChapters := 0
			for range min(workerCount, 24, len(pending)) {
				wg.Go(func() {
					for ctx.Err() == nil {
						n := int(next.Add(1)) - 1
						if n >= len(pending) {
							return
						}
						idx := pending[n]
						chapter := book.Chapters[idx]
						loaded, fetchErr := client.FetchChapter(ctx, ref.BookID, chapter)
						label := chapter.Title
						switch {
						case fetchErr != nil:
							label = "[失败] " + label
						case loaded.Locked:
							fetchErr = errors.New("付费章节只返回试读片段，未写入正文")
							label = "[试读] " + label
						case strings.TrimSpace(loaded.Content) == "":
							fetchErr = errors.New("内容为空")
							label = "[空内容] " + label
						default:
							loaded = textconv.NormalizeChapterLocale(loaded, resolved.General.LocaleStyle)
							loaded.Downloaded = true
							book.Chapters[idx] = loaded
							label = loaded.Title
						}
						mu.Lock()
						if fetchErr != nil {
							failedChapters++
							r.Console.Warnf("跳过章节 %s: %v", chapter.Title, fetchErr)
						} else {
							succeeded++
						}
						processedChapters++
						r.Progress.OnBookProgress(processedChapters, len(book.Chapters), label)
						mu.Unlock()
					}
				})
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return results, err
			}
			if failedChapters == len(pending) {
				return results, fmt.Errorf("渠道 %s 的章节抓取全部失败或为空，请检查登录状态/Cookie/章节可见性", siteKey)
			}
		}

		// 目录里没拿到正文的付费章节只是占位项，导出前剔除，避免产出空章节标题。
		if pruned, removed := pruneLockedEmptyChapters(book.Chapters); removed > 0 {
			r.Console.Warnf("渠道 %s 有 %d 章为未购买的付费章节，只保留在目录中，不写入导出文件", siteKey, removed)
			book.Chapters = pruned
			processedChapters = len(book.Chapters)
		}

		if err := ctx.Err(); err != nil {
			return results, err
		}
		r.Progress.OnBookComplete(processedChapters, len(book.Chapters))
		if !bookHasUsableContent(book) {
			return results, fmt.Errorf("渠道 %s 导出的正文为空，已中止导出", siteKey)
		}
		if succeeded < len(book.Chapters) {
			r.Console.Warnf("渠道 %s 有 %d/%d 章抓取失败或为空", siteKey, len(book.Chapters)-succeeded, len(book.Chapters))
		}
		book.Site = siteKey
		if book.DownloadedAt.IsZero() {
			book.DownloadedAt = time.Now().UTC()
		}
		book.UpdatedAt = time.Now().UTC()

		if err := r.Library.SaveBookStage(siteKey, "raw", book); err != nil {
			return results, err
		}

		processed, stage := r.Pipeline.Run(book, resolved.General.Processors)
		if stage == "" {
			stage = "raw"
		}
		if !bookHasUsableContent(processed) {
			return results, fmt.Errorf("渠道 %s 处理后的正文为空，已中止导出", siteKey)
		}
		if stage != "raw" {
			if err := r.Library.SaveBookStage(siteKey, stage, processed); err != nil {
				return results, err
			}
		}

		result := DownloadResult{Book: book, Processed: processed, Stage: stage}
		if !skipExport {
			exported, err := r.Exporter.Export(processed, siteKey, resolved.General.Output, resolved.General.OutputDir, formats)
			if err != nil {
				return results, err
			}
			result.Exported = exported
		}

		results = append(results, result)
	}

	return results, nil
}

func shouldReuseChapterCache(general config.GeneralConfig) bool {
	return !general.DisableCache && general.CacheChapter
}

func mergeExistingChapters(siteKey string, target *model.Book, existing *model.Book) {
	if target == nil || existing == nil {
		return
	}
	byID := make(map[string]model.Chapter, len(existing.Chapters))
	for _, chapter := range existing.Chapters {
		if chapter.ID != "" && canReuseChapterContentForSite(siteKey, chapter.Content) {
			byID[chapter.ID] = chapter
		}
	}
	for idx, chapter := range target.Chapters {
		if cached, ok := byID[chapter.ID]; ok {
			target.Chapters[idx].Content = cached.Content
			target.Chapters[idx].Downloaded = true
			if target.Chapters[idx].Title == "" {
				target.Chapters[idx].Title = cached.Title
			}
		}
	}
}

func canReuseChapterContentForSite(siteKey, content string) bool {
	if !canReuseChapterContent(content) {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(siteKey), "esjzone") {
		return true
	}
	normalized := normalizeContentForValidation(content)
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	return utf8.RuneCountInString(strings.TrimSpace(normalized)) >= 20
}

func canReuseChapterContent(content string) bool {
	content = normalizeContentForValidation(content)
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		marker, _, _ := strings.Cut(trimmed, " ")
		switch marker {
		case "[插图]", "[插圖]", "[图片]", "[圖片]", "[??]":
			return false
		}
	}
	return strings.TrimSpace(content) != ""
}

func normalizeContentForValidation(content string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\u200b", "")
	content = strings.ReplaceAll(content, "\u200c", "")
	content = strings.ReplaceAll(content, "\u200d", "")
	content = strings.ReplaceAll(content, "\ufeff", "")
	return content
}

func bookHasUsableContent(book *model.Book) bool {
	if book == nil {
		return false
	}
	for _, chapter := range book.Chapters {
		if canReuseChapterContent(chapter.Content) {
			return true
		}
	}
	return false
}

// pruneLockedEmptyChapters 剔除「付费且没拿到正文」的目录占位项，并把保留下来的
// 章节顺序重新编号。removed 为剔除数量；全部章节都是占位项时原样返回，
// 交给上层按空内容报错。
func pruneLockedEmptyChapters(chapters []model.Chapter) ([]model.Chapter, int) {
	skip := func(ch model.Chapter) bool { return ch.Locked && !canReuseChapterContent(ch.Content) }
	if !slices.ContainsFunc(chapters, skip) {
		return chapters, 0
	}
	kept := slices.DeleteFunc(slices.Clone(chapters), skip)
	if len(kept) == 0 {
		return chapters, 0
	}
	for i := range kept {
		kept[i].Order = i + 1
	}
	return kept, len(chapters) - len(kept)
}

func (r *Runtime) Search(ctx context.Context, sites []string, keyword string, overallLimit, perSiteLimit int) ([]model.SearchResult, error) {
	if len(sites) == 0 {
		sites = r.Registry.Keys()
	}

	results := make([]model.SearchResult, 0)
	for _, siteKey := range sites {
		resolved := r.Config.ResolveSiteConfig(siteKey)
		client, err := r.Registry.Build(siteKey, resolved)
		if err != nil {
			return results, err
		}

		limit := perSiteLimit
		if limit <= 0 {
			limit = 10
		}
		items, err := client.Search(ctx, keyword, limit)
		if err != nil {
			return results, err
		}
		results = append(results, items...)
		if overallLimit > 0 && len(results) >= overallLimit {
			return textconv.NormalizeSearchResultsLocale(results[:overallLimit], resolved.General.LocaleStyle), nil
		}
	}

	localeStyle := r.Config.General.LocaleStyle
	if len(sites) > 0 {
		localeStyle = r.Config.ResolveSiteConfig(sites[0]).General.LocaleStyle
	}
	return textconv.NormalizeSearchResultsLocale(results, localeStyle), nil
}

// LoadStoredBook normalizes older cached chapters before testing completeness
// or exporting them. Reading a cache never rewrites the user's original files.
func (r *Runtime) LoadStoredBook(siteKey, bookID, stage string) (*model.Book, string, error) {
	book, stage, err := r.Library.LoadBook(siteKey, bookID, stage)
	if err == nil && siteKey == "biquge345" {
		for i, ch := range book.Chapters {
			book.Chapters[i] = site.CleanBiquge345Chapter(ch)
		}
	}
	return book, stage, err
}

func (r *Runtime) Export(siteKey string, books []model.BookRef, stage string, formats []string) ([]string, error) {
	resolved := r.Config.ResolveSiteConfig(siteKey)
	if len(books) == 0 {
		books = resolved.BookIDs
	}
	if len(books) == 0 {
		return nil, fmt.Errorf("导出时没有提供书籍 ID")
	}

	created := make([]string, 0)
	for _, ref := range books {
		book, usedStage, err := r.LoadStoredBook(siteKey, ref.BookID, stage)
		if err != nil {
			return created, err
		}
		paths, err := r.Exporter.Export(book, siteKey, resolved.General.Output, resolved.General.OutputDir, formats)
		if err != nil {
			return created, err
		}
		created = append(created, paths...)
		r.Console.Infof("已从阶段 %s 导出 %s/%s", usedStage, siteKey, ref.BookID)
	}
	return created, nil
}

func (r *Runtime) ListStoredSites() ([]string, error) {
	return r.Library.ListSites()
}

func (r *Runtime) ListStoredBooks(siteKey string) ([]store.BookSummary, error) {
	return r.Library.ListBooks(siteKey)
}

func (r *Runtime) CleanLogs(dryRun bool) ([]string, error) {
	logDir := r.Config.General.Debug.LogDir
	entries, err := os.ReadDir(logDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	removed := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		path := filepath.Join(logDir, entry.Name())
		removed = append(removed, path)
		if !dryRun {
			if err := os.Remove(path); err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

func (r *Runtime) CleanCache(siteKey string) error {
	return store.NewLibrary(r.Config.General.CacheDir).RemoveAll(siteKey)
}

func (r *Runtime) CleanAllBooks(siteKey string) error {
	return r.Library.RemoveAll(siteKey)
}

func (r *Runtime) CleanBooks(siteKey string, books []model.BookRef, stage string, removeChapters, removeMetadata, removeMedia, removeAll bool) error {
	for _, ref := range books {
		if err := r.Library.RemoveBook(siteKey, ref.BookID, stage, removeChapters, removeMetadata, removeMedia, removeAll); err != nil {
			return err
		}
	}
	return nil
}
