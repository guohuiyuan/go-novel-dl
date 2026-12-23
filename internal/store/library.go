package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"github.com/guohuiyuan/go-novel-dl/internal/fileutil"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

type BookSummary struct {
	Site         string
	BookID       string
	Title        string
	Author       string
	Stage        string
	ModifiedAt   time.Time
	ChapterCount int
}

type PipelineState struct {
	LatestStage string            `json:"latest_stage"`
	Stages      []string          `json:"stages"`
	UpdatedAt   time.Time         `json:"updated_at"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

type Library struct {
	baseDir string
}

// Web tasks construct separate Library instances for the same directory.
// Stripe locks by book to serialize a stage update across its three files
// without retaining one mutex per downloaded book.
var bookLocks [64]sync.RWMutex
var bookSeed = maphash.MakeSeed()

func (l *Library) bookLock(site, bookID string) *sync.RWMutex {
	key := strings.ToLower(l.bookDir(site, bookID))
	return &bookLocks[maphash.String(bookSeed, key)%uint64(len(bookLocks))]
}

type bookInfo struct {
	Site         string    `json:"site"`
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Author       string    `json:"author"`
	Description  string    `json:"description,omitempty"`
	SourceURL    string    `json:"source_url,omitempty"`
	CoverURL     string    `json:"cover_url,omitempty"`
	Tags         []string  `json:"tags,omitempty"`
	DownloadedAt time.Time `json:"downloaded_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	ChapterCount int       `json:"chapter_count"`
}

type chapterRow struct {
	ID         uint   `gorm:"primaryKey"`
	ChapterID  string `gorm:"index:idx_chapter_unique,unique"`
	Title      string `gorm:"index:idx_chapter_title"`
	Content    string `gorm:"type:text"`
	URL        string `gorm:"index:idx_chapter_url"`
	Volume     string
	OrderIndex int `gorm:"index:idx_chapter_unique,unique;index:idx_chapter_order"`
	Downloaded bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

func (chapterRow) TableName() string {
	return "chapters"
}

func NewLibrary(baseDir string) *Library {
	return &Library{baseDir: baseDir}
}

func (l *Library) BaseDir() string {
	return l.baseDir
}

// ImportBook checks for a previous download under the same lock as the write.
// A cache package never controls the stage name or supplies database files.
func (l *Library) ImportBook(book *model.Book, replace bool) error {
	if book == nil || !validKey(book.Site) || book.Site != sanitize(book.Site) || !validKey(book.ID) ||
		!fs.ValidPath(book.ID) || len(book.ID) > 255 || strings.ContainsAny(book.ID, "\x00\r\n") {
		return os.ErrInvalid
	}
	// Some sites use category/id. bookDir flattens it into category_id.
	for part := range strings.SplitSeq(book.ID, "/") {
		if part != sanitize(part) || strings.HasSuffix(part, ".") {
			return os.ErrInvalid
		}
	}
	lock := l.bookLock(book.Site, book.ID)
	lock.Lock()
	defer lock.Unlock()
	stage, err := l.LatestStage(book.Site, book.ID)
	if err == nil {
		var existing bookInfo
		if err := readJSON(l.infoPath(book.Site, book.ID, stage), &existing); err != nil {
			return err
		}
		if existing.Site != book.Site || existing.ID != book.ID {
			return os.ErrInvalid
		}
		if !replace {
			return os.ErrExist
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return l.saveBookStageLocked(book.Site, "raw", book)
}

func (l *Library) SaveBookStage(site, stage string, book *model.Book) error {
	if book == nil {
		return fmt.Errorf("book is nil")
	}
	if site == "" {
		site = book.Site
	}
	if !validKey(site) || !validKey(book.ID) {
		return fmt.Errorf("invalid site or book id")
	}
	if stage == "" {
		stage = "raw"
	}

	lock := l.bookLock(site, book.ID)
	lock.Lock()
	defer lock.Unlock()
	return l.saveBookStageLocked(site, stage, book)
}

func (l *Library) saveBookStageLocked(site, stage string, book *model.Book) error {
	bookDir := l.bookDir(site, book.ID)
	if err := os.MkdirAll(bookDir, 0o755); err != nil {
		return err
	}

	meta := bookInfo{
		Site:         site,
		ID:           book.ID,
		Title:        book.Title,
		Author:       book.Author,
		Description:  book.Description,
		SourceURL:    book.SourceURL,
		CoverURL:     book.CoverURL,
		Tags:         append([]string(nil), book.Tags...),
		DownloadedAt: book.DownloadedAt,
		UpdatedAt:    book.UpdatedAt,
		ChapterCount: len(book.Chapters),
	}

	state, err := l.LoadPipeline(site, book.ID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// Reject invalid timestamps before mutating the existing chapter table.
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := l.writeChaptersSQLite(site, book.ID, stage, book.Chapters); err != nil {
		return err
	}
	if err := fileutil.Replace(l.infoPath(site, book.ID, stage), func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	}); err != nil {
		return err
	}
	state.LatestStage = stage
	state.UpdatedAt = time.Now().UTC()
	if !slices.Contains(state.Stages, stage) {
		state.Stages = append(state.Stages, stage)
	}
	return writeJSON(l.pipelinePath(site, book.ID), state)
}

// A metadata file alone can survive a chapters-only cleanup.
func (l *Library) BookCached(site, bookID string) (bool, error) {
	lock := l.bookLock(site, bookID)
	lock.RLock()
	defer lock.RUnlock()
	if !validKey(site) || !validKey(bookID) {
		return false, nil
	}
	stage, err := l.LatestStage(site, bookID)
	if err == nil {
		if _, err = os.Stat(l.infoPath(site, bookID, stage)); err == nil {
			_, err = os.Stat(l.chaptersPath(site, bookID, stage))
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (l *Library) LoadBook(site, bookID, stage string) (*model.Book, string, error) {
	book, stage, _, err := l.loadBook(site, bookID, stage, 1, 0, false)
	return book, stage, err
}

// LoadBookPage reads just the requested page of the latest stage.
func (l *Library) LoadBookPage(site, bookID string, page, size int) (*model.Book, int, error) {
	book, _, total, err := l.loadBook(site, bookID, "", page, size, false)
	return book, total, err
}

// LoadCatalogPage returns the same ordering and metadata without loading chapter bodies.
func (l *Library) LoadCatalogPage(site, bookID string, page, size int) (*model.Book, int, error) {
	book, _, total, err := l.loadBook(site, bookID, "", page, size, true)
	return book, total, err
}

func (l *Library) loadBook(site, bookID, stage string, page, size int, catalogOnly bool) (*model.Book, string, int, error) {
	lock := l.bookLock(site, bookID)
	lock.RLock()
	defer lock.RUnlock()
	if !validKey(site) || !validKey(bookID) {
		return nil, "", 0, os.ErrInvalid
	}
	if stage == "" || stage == "latest" {
		latest, err := l.LatestStage(site, bookID)
		if err != nil {
			return nil, "", 0, err
		}
		stage = latest
	}
	var book model.Book
	if err := readJSON(l.infoPath(site, bookID, stage), &book); err != nil {
		return nil, "", 0, err
	}
	db, err := l.openChapters(site, bookID, stage)
	if err != nil {
		return nil, "", 0, err
	}
	defer db.Close()
	var total int
	if err = db.QueryRow("SELECT count(*) FROM chapters").Scan(&total); err != nil {
		return nil, "", 0, err
	}
	limit, offset := total, 0
	if size > 0 && total > 0 {
		offset = min(max(page, 1)-1, (total-1)/size) * size
		limit = min(size, total-offset)
	}
	// Sort row IDs first. Legacy files have no order-only index, so a
	// straight ORDER BY ... LIMIT would sort every chapter body as well.
	query := selectChapter
	if catalogOnly {
		query = "SELECT chapter_id,title,'' AS content,url,volume,order_index,downloaded FROM chapters"
	}
	var args []any
	if limit < total {
		query += " WHERE id IN (SELECT id FROM chapters ORDER BY order_index,id LIMIT ? OFFSET ?)"
		args = []any{limit, offset}
	}
	rows, err := db.Query(query+" ORDER BY order_index,id", args...)
	if err != nil {
		return nil, "", 0, err
	}
	defer rows.Close()
	book.Chapters = make([]model.Chapter, 0, limit)
	for rows.Next() {
		ch, err := scanChapter(rows)
		if err != nil {
			return nil, "", 0, err
		}
		book.Chapters = append(book.Chapters, ch)
	}
	return &book, stage, total, rows.Err()
}

// LookupChapter prefers the ID, then the URL, then the title. Skip blank
// matches, including when a source has reused an ID across volumes.
func (l *Library) LookupChapter(site, bookID string, q model.Chapter) (model.Chapter, error) {
	lock := l.bookLock(site, bookID)
	lock.RLock()
	defer lock.RUnlock()
	stage, err := l.LatestStage(site, bookID)
	if err != nil {
		return model.Chapter{}, err
	}
	db, err := l.openChapters(site, bookID, stage)
	if err != nil {
		return model.Chapter{}, err
	}
	defer db.Close()
	keys := []struct{ column, value string }{
		{"chapter_id", q.ID}, {"url", q.URL}, {"title", q.Title},
	}
	// When the exact chapter exists but has no body, a repeated title
	// (e.g. in another volume) must not silently supply the wrong text.
	matchedIdentity := false
	for _, key := range keys {
		if key.value == "" || (matchedIdentity && key.column == "title") {
			continue
		}
		rows, err := db.Query(selectChapter+" WHERE "+key.column+" = ? ORDER BY order_index,id", key.value)
		if err != nil {
			return model.Chapter{}, err
		}
		for rows.Next() {
			matchedIdentity = true
			ch, err := scanChapter(rows)
			if err != nil || strings.TrimSpace(ch.Content) != "" {
				rows.Close()
				return ch, err
			}
		}
		if err := rows.Err(); err != nil {
			return model.Chapter{}, err
		}
	}
	return model.Chapter{}, sql.ErrNoRows
}

func (l *Library) LoadPipeline(site, bookID string) (PipelineState, error) {
	if !validKey(site) || !validKey(bookID) {
		return PipelineState{}, os.ErrInvalid
	}
	var state PipelineState
	err := readJSON(l.pipelinePath(site, bookID), &state)
	return state, err
}

func (l *Library) LatestStage(site, bookID string) (string, error) {
	state, err := l.LoadPipeline(site, bookID)
	if err != nil {
		return "", err
	}
	if state.LatestStage == "" {
		return "", os.ErrNotExist
	}
	return state.LatestStage, nil
}

func (l *Library) ListSites() ([]string, error) {
	entries, err := os.ReadDir(l.baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	sites := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			sites = append(sites, entry.Name())
		}
	}

	return sites, nil
}

func (l *Library) ListBooks(site string) ([]BookSummary, error) {
	if !validKey(site) {
		return nil, os.ErrInvalid
	}
	entries, err := os.ReadDir(filepath.Join(l.baseDir, sanitize(site)))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	books := make([]BookSummary, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		bookID := entry.Name()
		stage, err := l.LatestStage(site, bookID)
		if err != nil {
			continue
		}
		var book bookInfo
		if err := readJSON(l.infoPath(site, bookID, stage), &book); err != nil {
			continue
		}
		_, err = os.Stat(l.chaptersPath(site, bookID, stage))
		if err != nil {
			continue
		}
		books = append(books, BookSummary{
			Site:         site,
			BookID:       bookID,
			Title:        book.Title,
			Author:       book.Author,
			Stage:        stage,
			ModifiedAt:   book.UpdatedAt,
			ChapterCount: book.ChapterCount,
		})
	}

	return books, nil // os.ReadDir already sorts by name.
}

func (l *Library) RemoveAll(site string) error {
	if site == "" {
		base := filepath.Clean(l.baseDir)
		if base == "." || filepath.Base(base) == ".." || filepath.Dir(base) == base {
			return os.ErrInvalid
		}
		return os.RemoveAll(l.baseDir)
	}
	if !validKey(site) || sanitize(site) != site {
		return os.ErrInvalid
	}
	return os.RemoveAll(filepath.Join(l.baseDir, site))
}

func (l *Library) RemoveBook(site, bookID, stage string, removeChapters, removeMetadata, removeMedia, removeAll bool) error {
	if !validKey(site) || !validKey(bookID) || site != sanitize(site) {
		return os.ErrInvalid
	}
	lock := l.bookLock(site, bookID)
	lock.Lock()
	defer lock.Unlock()
	root, err := os.OpenRoot(l.baseDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer root.Close()
	dir := filepath.Join(sanitize(site), sanitize(bookID))
	if removeAll {
		return root.RemoveAll(dir)
	}
	if stage == "" {
		stage = "raw"
	}
	if removeMedia {
		if err := root.RemoveAll(filepath.Join(dir, "media")); err != nil {
			return err
		}
	}
	if !removeMetadata && !removeChapters {
		return nil
	}
	state, err := l.LoadPipeline(site, bookID)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for path, remove := range map[string]bool{
		"book_info." + sanitize(stage) + ".json":  removeMetadata,
		"chapters." + sanitize(stage) + ".sqlite": removeChapters,
	} {
		if remove {
			if err := root.Remove(filepath.Join(dir, path)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if len(state.Stages) == 0 {
		return nil
	}
	state.Stages = slices.DeleteFunc(state.Stages, func(s string) bool { return s == stage })
	if len(state.Stages) == 0 {
		if err := root.Remove(filepath.Join(dir, "pipeline.json")); err != nil {
			return err
		}
		_ = root.Remove(dir) // Only remove an empty directory.
		return nil
	}
	if state.LatestStage == stage {
		state.LatestStage = state.Stages[len(state.Stages)-1]
	}
	state.UpdatedAt = time.Now().UTC()
	return writeJSON(l.pipelinePath(site, bookID), state)
}

func (l *Library) bookDir(site, bookID string) string {
	return filepath.Join(l.baseDir, sanitize(site), sanitize(bookID))
}

func (l *Library) infoPath(site, bookID, stage string) string {
	return filepath.Join(l.bookDir(site, bookID), fmt.Sprintf("book_info.%s.json", sanitize(stage)))
}

func (l *Library) chaptersPath(site, bookID, stage string) string {
	return filepath.Join(l.bookDir(site, bookID), fmt.Sprintf("chapters.%s.sqlite", sanitize(stage)))
}

func (l *Library) pipelinePath(site, bookID string) string {
	return filepath.Join(l.bookDir(site, bookID), "pipeline.json")
}

func (l *Library) writeChaptersSQLite(site, bookID, stage string, chapters []model.Chapter) error {
	db, err := gorm.Open(sqlite.Open(l.chaptersPath(site, bookID, stage)+"?_pragma=busy_timeout(5000)"), &gorm.Config{})
	if err != nil {
		return err
	}
	pool, err := db.DB()
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.AutoMigrate(&chapterRow{}); err != nil {
		return err
	}
	rows := make([]chapterRow, 0, len(chapters))
	for idx, chapter := range chapters {
		rows = append(rows, chapterRow{
			ChapterID:  chapter.ID,
			Title:      chapter.Title,
			Content:    chapter.Content,
			URL:        chapter.URL,
			Volume:     chapter.Volume,
			OrderIndex: chooseOrder(chapter.Order, idx+1),
			Downloaded: chapter.Downloaded || chapter.Content != "",
		})
	}
	// A failed batch must not wipe out the previous download.
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM chapters").Error; err != nil || len(rows) == 0 {
			return err
		}
		// Keep each batch below SQLite's legacy 999-variable limit.
		return tx.CreateInBatches(rows, 90).Error
	})
}

const selectChapter = "SELECT chapter_id,title,content,url,volume,order_index,downloaded FROM chapters"

func scanChapter(rows *sql.Rows) (model.Chapter, error) {
	var c model.Chapter
	err := rows.Scan(&c.ID, &c.Title, &c.Content, &c.URL, &c.Volume, &c.Order, &c.Downloaded)
	return c, err
}

func (l *Library) openChapters(site, bookID, stage string) (*sql.DB, error) {
	path := l.chaptersPath(site, bookID, stage)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
}

func chooseOrder(existing, fallback int) int {
	if existing > 0 {
		return existing
	}
	return fallback
}

func writeJSON(path string, value any) error {
	return fileutil.Replace(path, func(w io.Writer) error {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(value)
	})
}

func readJSON(path string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

var pathReplacer = strings.NewReplacer("\\", "_", "/", "_", ":", "_", "*", "_", "?", "_", "\"", "_", "<", "_", ">", "_", "|", "_")

func sanitize(value string) string { return strings.TrimSpace(pathReplacer.Replace(value)) }

func validKey(value string) bool {
	name := sanitize(value)
	return strings.Trim(name, ". ") != "" && filepath.IsLocal(name)
}
