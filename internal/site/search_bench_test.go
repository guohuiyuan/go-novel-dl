package site

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

// Repeated queries against a local catalog. Vary the keyword each time.
func BenchmarkCatalogSearch(b *testing.B) {
	var cfg config.ResolvedSiteConfig
	cfg.General.CacheDir = b.TempDir()
	site := NewTianyabooksSite(cfg)
	items := make([]model.SearchResult, 3000)
	for i := range items {
		items[i] = model.SearchResult{Site: site.Key(), BookID: fmt.Sprint(i), Title: fmt.Sprintf("武俠故事%05d", i), Author: "試驗作者", Description: "這是用於測試離線檢索的故事簡介。", LatestChapter: "第一章"}
	}
	if err := writeCachedSearchIndex(filepath.Join(cfg.General.CacheDir, site.Key(), "search_index.json"), items); err != nil {
		b.Fatal(err)
	}
	i := 0
	for b.Loop() {
		i = (i + 997) % len(items)
		got, err := site.Search(context.Background(), fmt.Sprintf("武侠故事%05d", i), 10)
		if err != nil || len(got) != 1 || got[0].BookID != items[i].BookID {
			b.Fatal(err, got)
		}
	}
}
