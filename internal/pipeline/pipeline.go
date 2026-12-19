package pipeline

import (
	"strings"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

type Runner struct{}

func New() *Runner {
	return &Runner{}
}

func (r *Runner) Run(book *model.Book, processors []config.ProcessorConfig) (*model.Book, string) {
	if book == nil {
		return nil, ""
	}

	current := book.Clone()
	stage := "raw"
	for _, processor := range processors {
		stage = processor.Name
		if !strings.EqualFold(strings.TrimSpace(stage), "cleaner") {
			continue
		}
		for idx, chapter := range current.Chapters {
			content := strings.ReplaceAll(chapter.Content, "\r\n", "\n")
			content = strings.ReplaceAll(content, "\r", "\n")
			if processor.RemoveInvisible {
				content = strings.ReplaceAll(content, "\u200b", "")
				content = strings.ReplaceAll(content, "\ufeff", "")
			}
			current.Chapters[idx].Content = strings.TrimSpace(content)
		}
	}
	current.UpdatedAt = time.Now().UTC()
	return current, stage
}
