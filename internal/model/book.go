package model

import (
	"slices"
	"time"
)

type BookRef struct {
	BookID    string   `json:"book_id"`
	StartID   string   `json:"start_id,omitempty"`
	EndID     string   `json:"end_id,omitempty"`
	IgnoreIDs []string `json:"ignore_ids,omitempty"`
}

type Chapter struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Content string `json:"content"`
	URL     string `json:"url,omitempty"`
	Volume  string `json:"volume,omitempty"`
	Order   int    `json:"order,omitempty"`
	// Locked 表示该章在源站属于付费/受限内容：目录里照常展示，但默认不参与下载，
	// 直接抓取通常只能拿到试读片段。
	Locked     bool `json:"locked,omitempty"`
	Downloaded bool `json:"downloaded,omitempty"`
}

type Book struct {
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
	Chapters     []Chapter `json:"chapters"`
}

type SearchResult struct {
	Site          string `json:"site"`
	BookID        string `json:"book_id"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	Description   string `json:"description,omitempty"`
	URL           string `json:"url,omitempty"`
	LatestChapter string `json:"latest_chapter,omitempty"`
	CoverURL      string `json:"cover_url,omitempty"`
}

func (b *Book) Clone() *Book {
	if b == nil {
		return nil
	}

	clone := *b
	clone.Tags = slices.Clone(b.Tags)
	clone.Chapters = slices.Clone(b.Chapters)
	return &clone
}
