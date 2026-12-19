package pipeline

import (
	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
	"testing"
)

func TestPipelineIsolatesRawBook(t *testing.T) {
	const original = "  a\r\nb\u200b\ufeff "
	raw := &model.Book{Tags: []string{"original"}, Chapters: []model.Chapter{{Content: original}}}
	got, stage := New().Run(raw, []config.ProcessorConfig{{Name: "raw"}, {Name: "cleaner", RemoveInvisible: true}, {Name: "custom"}})
	got.Tags[0] = "processed"
	if stage != "custom" || got.Chapters[0].Content != "a\nb" || raw.Chapters[0].Content != original || raw.Tags[0] != "original" {
		t.Fatal(stage, raw, got)
	}
}
