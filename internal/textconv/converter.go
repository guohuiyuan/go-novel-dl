package textconv

import (
	"strings"

	opencc "github.com/liuzl/gocc"

	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

var t2s, t2sErr = opencc.New("t2s")

func NormalizeBookLocale(book *model.Book, localeStyle string) *model.Book {
	if book == nil {
		return nil
	}
	if !simplified(localeStyle) {
		return book
	}
	converted := book.Clone()
	converted.Title = ToSimplified(converted.Title)
	converted.Author = ToSimplified(converted.Author)
	converted.Description = ToSimplified(converted.Description)
	for idx, tag := range converted.Tags {
		converted.Tags[idx] = ToSimplified(tag)
	}
	for idx, chapter := range converted.Chapters {
		converted.Chapters[idx] = simplifyChapter(chapter)
	}
	return converted
}

func ToSimplified(value string) string {
	if strings.TrimSpace(value) == "" {
		return value
	}
	if t2sErr != nil || t2s == nil {
		return value
	}
	converted, err := t2s.Convert(value)
	if err != nil {
		return value
	}
	return converted
}

func NormalizeSearchResultsLocale(results []model.SearchResult, localeStyle string) []model.SearchResult {
	if !simplified(localeStyle) {
		return results
	}
	converted := make([]model.SearchResult, len(results))
	copy(converted, results)
	for idx, result := range converted {
		converted[idx].Title = ToSimplified(result.Title)
		converted[idx].Author = ToSimplified(result.Author)
		converted[idx].Description = ToSimplified(result.Description)
		converted[idx].LatestChapter = ToSimplified(result.LatestChapter)
	}
	return converted
}

func simplified(style string) bool {
	switch strings.ToLower(strings.TrimSpace(style)) {
	case "simplified", "zh_cn", "zh-cn", "zh-hans":
		return true
	}
	return false
}

func NormalizeChapterLocale(ch model.Chapter, style string) model.Chapter {
	if simplified(style) {
		return simplifyChapter(ch)
	}
	return ch
}

func simplifyChapter(ch model.Chapter) model.Chapter {
	ch.Title = ToSimplified(ch.Title)
	ch.Content = ToSimplified(ch.Content)
	ch.Volume = ToSimplified(ch.Volume)
	return ch
}
