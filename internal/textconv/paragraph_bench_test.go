package textconv

import (
	"strings"
	"testing"
)

func BenchmarkNormalizeParagraphs(b *testing.B) {
	for name, text := range map[string]string{
		"Wrapped":  strings.Repeat("这个段落在源站按固定宽度分行显示\n", 3000),
		"LongLine": strings.Repeat("正文", 50000),
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if NormalizeParagraphs(text) == "" {
					b.Fatal("empty result")
				}
			}
		})
	}
}

func BenchmarkCleanAdContent(b *testing.B) {
	body := strings.Repeat("这是一行普通的章节内容，经过排版和换行。\n", 150)
	for b.Loop() {
		if CleanAdContent(body) != body {
			b.Fatal("changed prose")
		}
	}
}
