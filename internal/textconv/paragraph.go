package textconv

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	contentDateLineRe      = regexp.MustCompile(`^\d{2,4}[-./年]\d{1,2}[-./月]\d{1,2}日?$`)
	contentChapterLineRe   = regexp.MustCompile(`^第[0-9零〇一二三四五六七八九十百千万两]+[章节回卷篇]`)
	contentImageLineRe     = regexp.MustCompile(`^(?:!\[|\[(?:图片|圖片|插图|插圖|\?\?)\]|<img\b)`)
	paragraphTrailingClose = "」』”’）)】》〉"
	paragraphContinuation  = "，,、；;：:。.！!？?）)】》」』”’…"
	paragraphTerminals     = "。！？!?…；;．."
	paragraphOpeningMarks  = "「『“‘\""
)

const (
	paragraphWrapMinWidth        = 16
	paragraphWrapTolerance       = 6
	paragraphWrapMinCluster      = 6
	paragraphWrapMinUnterminated = 2
)

// NormalizeParagraphs repairs chapter text that was split into fixed-width
// display lines by source sites. Adjacent fragments are joined until the
// previous line reaches a real paragraph boundary. A blank line is treated as
// an explicit paragraph break and is never joined across, so sources that
// already emit structured paragraphs keep their boundaries.
func NormalizeParagraphs(content string) string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	content = strings.ReplaceAll(content, "\u00a0", " ")

	paragraphs := make([]string, 0, 32)
	block := make([]string, 0, 32)
	flush := func() {
		paragraphs = append(paragraphs, joinParagraphBlock(block)...)
		block = block[:0]
	}
	for raw := range strings.SplitSeq(content, "\n") {
		line := normalizeParagraphLine(raw)
		if line == "" {
			flush()
			continue
		}
		block = append(block, line)
	}
	flush()
	return strings.Join(paragraphs, "\n")
}

// joinParagraphBlock 复刻固定宽度折行的拼接规则，只在同一段落块内生效。
func joinParagraphBlock(lines []string) []string {
	if len(lines) == 0 {
		return nil
	}
	if len(lines) == 1 {
		return lines
	}
	wrapWidth := detectFixedWrapWidth(lines)
	paragraphs := make([]string, 0, len(lines))
	var joined strings.Builder
	start := 0
	standalone := isStandaloneContentLine(lines[0])
	for i := 1; i <= len(lines); i++ {
		if i < len(lines) {
			previous, line := lines[i-1], lines[i]
			prevStandalone := standalone
			standalone = isStandaloneContentLine(line)
			if !prevStandalone && !standalone && shouldJoinParagraph(previous, line, wrapWidth) {
				if joined.Len() == 0 {
					joined.WriteString(previous)
				}
				last, _ := utf8.DecodeLastRuneInString(previous)
				first, _ := utf8.DecodeRuneInString(line)
				if needsParagraphSpace(last, first) {
					joined.WriteByte(' ')
				}
				joined.WriteString(line)
				continue
			}
		}
		paragraph := lines[start]
		if joined.Len() > 0 {
			paragraph = joined.String()
			joined.Reset()
		}
		paragraphs = append(paragraphs, paragraph)
		start = i
	}
	return paragraphs
}

func normalizeParagraphLine(line string) string {
	trimmed := strings.TrimSpace(line)
	// Keep image markdown byte-for-byte; base64 payloads must never be
	// whitespace-collapsed or split as ordinary prose.
	if contentImageLineRe.MatchString(trimmed) {
		return trimmed
	}
	if strings.IndexFunc(trimmed, unicode.IsSpace) < 0 {
		return trimmed
	}
	return strings.Join(strings.Fields(trimmed), " ")
}

func isStandaloneContentLine(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" {
		return true
	}
	if contentDateLineRe.MatchString(line) || contentImageLineRe.MatchString(line) {
		return true
	}
	if contentChapterLineRe.MatchString(line) && utf8.RuneCountInString(line) <= 48 {
		return true
	}
	return strings.HasPrefix(line, "－－") && strings.HasSuffix(line, "完")
}

func detectFixedWrapWidth(lines []string) int {
	if len(lines) < paragraphWrapMinCluster {
		return 0
	}
	type counts struct{ lines, open int }
	widths := make(map[int]counts)
	maxLength := 0
	eligibleLines := 0
	for _, line := range lines {
		if line == "" || isStandaloneContentLine(line) {
			continue
		}
		length := utf8.RuneCountInString(line)
		if length < paragraphWrapMinWidth {
			continue
		}
		eligibleLines++
		c := widths[length]
		c.lines++
		if !hasParagraphTerminal(line) {
			c.open++
		}
		widths[length] = c
		if length > maxLength {
			maxLength = length
		}
	}

	bestWidth := 0
	bestCluster := 0
	// A winning window can slide right until its shortest line would
	// drop out or it reaches maxLength. Only test those right edges.
	for width := range widths {
		candidate := min(width+paragraphWrapTolerance, maxLength)
		cluster, unterminated := 0, 0
		for length := candidate - paragraphWrapTolerance; length <= candidate; length++ {
			c := widths[length]
			cluster += c.lines
			unterminated += c.open
		}
		if cluster < paragraphWrapMinCluster || unterminated < paragraphWrapMinUnterminated ||
			cluster*2 < eligibleLines {
			continue
		}
		if cluster > bestCluster || (cluster == bestCluster && candidate > bestWidth) {
			bestWidth = candidate
			bestCluster = cluster
		}
	}
	return bestWidth
}

func shouldJoinParagraph(previous, current string, wrapWidth int) bool {
	previous = strings.TrimSpace(previous)
	current = strings.TrimSpace(current)
	if previous == "" || current == "" {
		return false
	}
	first, _ := utf8.DecodeRuneInString(current)
	if strings.ContainsRune(paragraphContinuation, first) {
		return true
	}
	if hasParagraphTerminal(previous) {
		if strings.ContainsRune(paragraphOpeningMarks, first) {
			return false
		}
		return isNearFixedWrapEdge(previous, wrapWidth)
	}
	return true
}

func isNearFixedWrapEdge(line string, wrapWidth int) bool {
	if wrapWidth <= 0 {
		return false
	}
	length := utf8.RuneCountInString(strings.TrimSpace(line))
	return length >= wrapWidth-paragraphWrapTolerance
}

func hasParagraphTerminal(value string) bool {
	value = strings.TrimSpace(value)
	for value != "" {
		last, size := utf8.DecodeLastRuneInString(value)
		if unicode.IsSpace(last) {
			value = strings.TrimSpace(value[:len(value)-size])
			continue
		}
		if strings.ContainsRune(paragraphTrailingClose, last) {
			value = strings.TrimSpace(value[:len(value)-size])
			continue
		}
		return strings.ContainsRune(paragraphTerminals, last)
	}
	return false
}

func needsParagraphSpace(left, right rune) bool {
	return left < utf8.RuneSelf && right < utf8.RuneSelf &&
		(unicode.IsLetter(left) || unicode.IsDigit(left)) &&
		(unicode.IsLetter(right) || unicode.IsDigit(right))
}
