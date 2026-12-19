package web

import (
	"fmt"
	"strings"
	"testing"

	"github.com/guohuiyuan/go-novel-dl/internal/app"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"github.com/guohuiyuan/go-novel-dl/internal/store"
)

func BenchmarkLocalReading(b *testing.B) {
	lib := store.NewLibrary(b.TempDir())
	svc := &Service{Runtime: &app.Runtime{Library: lib}}
	book := &model.Book{Site: "test", ID: "1", Chapters: make([]model.Chapter, 3000)}
	body := strings.Repeat("这是正文。", 600)
	for i := range book.Chapters {
		id := fmt.Sprint(i + 1)
		book.Chapters[i] = model.Chapter{ID: id, Title: "chapter " + id, URL: "/read/" + id, Content: body + id}
	}
	if err := lib.SaveBookStage(book.Site, "raw", book); err != nil {
		b.Fatal(err)
	}
	for _, key := range []string{"ID", "URL", "Title"} {
		b.Run(key, func(b *testing.B) {
			i := 0
			for b.Loop() {
				i = (i + 997) % len(book.Chapters)
				want := book.Chapters[i]
				var query model.Chapter
				switch key {
				case "ID":
					query.ID = want.ID
				case "URL":
					query.URL = want.URL
				case "Title":
					query.Title = want.Title
				}
				if ch, ok := svc.lookupChapterInLibrary(book.Site, book.ID, query); !ok || ch.Content != want.Content {
					b.Fatal("wrong chapter", i)
				}
			}
		})
	}
	b.Run("ListBooks", func(b *testing.B) {
		for b.Loop() {
			items, err := lib.ListBooks(book.Site)
			if err != nil || len(items) != 1 || items[0].ChapterCount != len(book.Chapters) {
				b.Fatal(items, err)
			}
		}
	})
	b.Run("LoadBook", func(b *testing.B) {
		for b.Loop() {
			got, _, err := lib.LoadBook(book.Site, book.ID, "")
			if err != nil || len(got.Chapters) != len(book.Chapters) {
				b.Fatal(err)
			}
		}
	})
}
