package web

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

const (
	cacheSuffix    = ".novel.gz"
	cacheFormat    = "novel-dl/1"
	maxPackageSize = 64 << 20
	maxBookSize    = 128 << 20
	maxHeaderSize  = 256 << 10
	maxChapterSize = 8 << 20
	maxChapters    = 50000
)

// A gzip stream of JSON records: metadata first, then one record per chapter.
// No filesystem paths, configuration database or SQLite pages are imported.
type cacheHeader struct {
	Format string     `json:"format"`
	Count  int        `json:"count"`
	Book   model.Book `json:"book"`
}

var errPackageSize = errors.New("缓存包超过大小或章节数限制")
var errPackageInvalid = errors.New("缓存包损坏或版本不支持，请重新导出")

func writeBookCache(out io.Writer, book *model.Book) error {
	if len(book.Chapters) > maxChapters {
		return errPackageSize
	}
	z := gzip.NewWriter(out)
	remaining := maxBookSize
	write := func(record any, limit int) error {
		data, err := json.Marshal(record)
		if err != nil {
			return err
		}
		remaining -= len(data) + 1
		if remaining < 0 || len(data) > limit {
			return errPackageSize
		}
		_, err = z.Write(append(data, '\n'))
		return err
	}
	header := cacheHeader{Format: cacheFormat, Count: len(book.Chapters), Book: *book}
	header.Book.Chapters = nil
	if err := write(header, maxHeaderSize); err != nil {
		return err
	}
	for i := range book.Chapters {
		if err := write(&book.Chapters[i], maxChapterSize); err != nil {
			return err
		}
	}
	return z.Close()
}

func readBookCache(in io.Reader) (*model.Book, error) {
	z, err := gzip.NewReader(in)
	if err != nil {
		return nil, errPackageInvalid
	}
	defer z.Close()
	limited := &io.LimitedReader{R: z, N: maxBookSize + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(nil, maxChapterSize+1)
	var header cacheHeader
	if !scanner.Scan() || len(scanner.Bytes()) > maxHeaderSize ||
		json.Unmarshal(scanner.Bytes(), &header) != nil || header.Format != cacheFormat ||
		header.Count < 1 || header.Count > maxChapters || header.Book.Chapters != nil {
		return nil, errPackageInvalid
	}
	book := &header.Book
	book.Chapters = make([]model.Chapter, 0, header.Count)
	for scanner.Scan() {
		var ch model.Chapter
		if len(book.Chapters) >= header.Count || json.Unmarshal(scanner.Bytes(), &ch) != nil ||
			(ch.ID == "" && ch.Title == "" && ch.URL == "") {
			return nil, errPackageInvalid
		}
		ch.Downloaded = strings.TrimSpace(ch.Content) != ""
		if !ch.Downloaded {
			ch.Content = ""
		}
		book.Chapters = append(book.Chapters, ch)
	}
	// Read to EOF to check the gzip checksum before modifying any local data.
	if limited.N == 0 {
		return nil, errPackageSize
	}
	if scanner.Err() != nil || len(book.Chapters) != header.Count {
		return nil, errPackageInvalid
	}
	return book, nil
}

func cacheFilename(title string) string {
	name := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`\/:*?"<>|`, r) {
			return '_'
		}
		return r
	}, title)
	runes := []rune(name)
	return "NovelDL-" + string(runes[:min(len(runes), 40)]) + "-*" + cacheSuffix
}

func (s *Service) exportBookCache(c *gin.Context) {
	var req struct {
		Site   string `json:"site"`
		BookID string `json:"book_id"`
	}
	if c.ContentType() != "application/json" || c.ShouldBindJSON(&req) != nil ||
		!siteSupportsDownload(s.Runtime.Registry, req.Site) || req.BookID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "无效的站点或书籍编号"})
		return
	}
	book, _, err := s.Runtime.LoadStoredBook(req.Site, req.BookID, "")
	if err != nil || book.Site != req.Site || book.ID != req.BookID {
		c.JSON(http.StatusNotFound, gin.H{"error": "未找到本地缓存，请先缓存这本书"})
		return
	}
	stats := exportResultFromBook(book, nil)
	if stats.CachedChapters == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "本地没有已缓存的正文"})
		return
	}
	dir := s.Config.General.OutputDir
	if err := os.MkdirAll(dir, 0755); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	f, err := os.CreateTemp(dir, cacheFilename(book.Title))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	err = errors.Join(writeBookCache(f, book), f.Close())
	if err == nil {
		info, statErr := os.Stat(f.Name())
		err = statErr
		if err == nil && info.Size() > maxPackageSize {
			err = errPackageSize
		}
	}
	if err != nil {
		os.Remove(f.Name())
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"path": f.Name(), "cached_chapters": stats.CachedChapters, "total_chapters": stats.TotalChapters})
}

func (s *Service) importBookCache(c *gin.Context) {
	if c.ContentType() != "application/octet-stream" {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "请选择 NovelDL 缓存包"})
		return
	}
	if c.Request.ContentLength > maxPackageSize {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": errPackageSize.Error()})
		return
	}
	book, err := readBookCache(http.MaxBytesReader(c.Writer, c.Request.Body, maxPackageSize))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	stats := exportResultFromBook(book, nil)
	if !siteSupportsDownload(s.Runtime.Registry, book.Site) || stats.CachedChapters == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缓存包没有正文或当前版本不支持该站点"})
		return
	}
	// Imported links may be used directly by the detail view.
	for _, link := range []*string{&book.SourceURL, &book.CoverURL} {
		u, err := url.Parse(*link)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			*link = ""
		}
	}
	replace := c.Query("replace_site") == book.Site && c.Query("replace_id") == book.ID
	err = s.Runtime.Library.ImportBook(book, replace)
	if errors.Is(err, os.ErrExist) {
		c.JSON(http.StatusConflict, gin.H{"site": book.Site, "book_id": book.ID, "title": book.Title,
			"cached_chapters": stats.CachedChapters, "total_chapters": stats.TotalChapters})
		return
	}
	if errors.Is(err, os.ErrInvalid) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "缓存包的站点或书籍编号无效"})
		return
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "缓存写入失败：" + err.Error()})
		return
	}
	s.resetContentCache()
	item, err := config.AddBookshelfBook(config.BookshelfBookInput{
		Site: book.Site, BookID: book.ID, Title: book.Title, Author: book.Author,
		CoverURL: book.CoverURL, Description: book.Description, SourceURL: book.SourceURL,
		TotalChapters: stats.TotalChapters, CachedChapters: stats.CachedChapters,
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "已写入缓存，但更新书架失败：" + err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"item": item})
}
