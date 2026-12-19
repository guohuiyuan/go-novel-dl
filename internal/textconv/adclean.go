package textconv

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/width"
)

var adDomainSuffixRe = regexp.MustCompile(`(?i)\.(?:com|net|org|cc|me|cn|xyz|top|vip|info|io|tv|la|co|site|online|club|link|app|live)(?:[^a-z0-9]|$)`)
var adBareDomainSuffixRe = regexp.MustCompile(`(?i)(?:com|net|org|cc|me|cn|xyz|top|vip|info|io|tv|la|co)(?:[^a-z0-9]|$)`)
var adObfuscatedEmailRe = regexp.MustCompile(`(?i)[a-z0-9][a-z0-9._%+\-]*@[a-z0-9][a-z0-9.\-]*\.(?:com|net|org|cc|me|cn|xyz|top|vip|info|io|tv|la|co|site|online|club|link|app|live)`)

var adMarkers = []string{
	"地址发布", "地址發布", "发布地址", "發布地址", "发布页", "發布頁",
	"最新地址", "永久地址", "备用地址", "備用地址", "最新网址", "最新網址",
	"永久网址", "永久網址", "备用网址", "備用網址",
	"请截图保存", "請截圖保存", "请记住本站", "請記住本站",
	"请收藏本站", "請收藏本站", "手机访问", "手機訪問",
	"加入书签", "加入書籤", "返回目录", "返回目錄",
	"点击下一页", "點擊下一頁", "本章未完",
	"发布邮箱", "發布郵箱", "发邮件到", "發郵件到",
	"发送任意邮件", "發送任意郵件",
	"龙腾小说",
}

var adURLPrefixes = []string{"http://", "https://", "www."}
var adTrailingSlogans = []string{"更多精彩", "更多彩"}
var adSuffixes = append([]string{"最新", "寻回", "找回"}, adMarkers...)
var adEmailLeads = []string{
	"地址发布邮箱", "地址發布郵箱", "联系邮箱", "聯繫郵箱",
	"发布邮箱", "發布郵箱", "电子邮箱", "電子郵箱",
	"发邮件到", "發郵件到", "邮件", "郵件", "邮箱", "郵箱",
}

type compactAdText struct {
	value      string
	offsets    []int
	obfuscated bool
}

type adTextRange struct {
	start int
	end   int
}

// CleanAdContent removes standalone site advertisements and obfuscated URL
// suffixes from chapter content. Normal prose before an appended advertisement
// is retained.
func CleanAdContent(content string) string {
	if content == "" {
		return content
	}

	lines := strings.Split(content, "\n")
	cleaned := make([]string, 0, len(lines))
	changed := false
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			cleaned = append(cleaned, line)
			continue
		}
		// Image markdown can contain very long base64 payloads. Ad patterns
		// such as "http" or ".com" may occur inside the encoded bytes, so never
		// run the ad cleaner on image lines or they get truncated mid-data-URI.
		if contentImageLineRe.MatchString(strings.TrimSpace(line)) {
			cleaned = append(cleaned, line)
			continue
		}
		value := CleanAdLine(line)
		if value == "" {
			changed = true
			continue
		}
		if value != line {
			changed = true
		}
		cleaned = append(cleaned, value)
	}
	if !changed {
		return content
	}
	return strings.Join(cleaned, "\n")
}

// CleanAdLine removes an obfuscated URL advertisement from one content line.
// URL ads are normally appended to a paragraph, so the prose before the first
// advertisement marker is kept while the advertisement suffix is discarded.
func CleanAdLine(line string) string {
	scan := compactAdLine(line)
	if strings.Contains(scan.value, "@") {
		if cleaned := removeAdEmailSpans(line, scan); cleaned != line {
			line = cleaned
			scan = compactAdLine(line)
		}
	}
	for {
		start, end, ok := inlineDecoratedAdMarkerRange(line, scan)
		if !ok {
			break
		}
		prefix := strings.TrimRightFunc(line[:start], isIgnoredAdRune)
		suffix := strings.TrimLeftFunc(line[end:], isIgnoredAdRune)
		line = strings.TrimSpace(prefix + suffix)
		scan = compactAdLine(line)
	}
	if cleaned := trimDanglingAdDecorationSuffix(line); cleaned != line {
		line = cleaned
		scan = compactAdLine(line)
	}
	if strings.TrimSpace(line) == "" {
		return ""
	}
	start := adMarkerOffset(scan)
	if urlStart := adURLStart(scan); urlStart >= 0 && (start < 0 || urlStart < start) {
		start = urlStart
	}
	if sloganStart := adTrailingSloganOffset(line); sloganStart >= 0 && (start < 0 || sloganStart < start) {
		start = sloganStart
	}
	if start < 0 {
		return line
	}

	prefix := strings.TrimSpace(line[:start])
	prefix = trimAdLeadSuffix(prefix)
	prefix = strings.TrimRightFunc(prefix, isDanglingAdRune)
	if !containsLetterOrDigit(prefix) {
		return ""
	}
	return prefix
}

func trimAdLeadSuffix(prefix string) string {
	scan := compactAdLine(prefix)
	if scan.value == "" {
		return prefix
	}
	start := -1
	for _, compactPhrase := range adSuffixes {
		if compactPhrase == "" || !strings.HasSuffix(scan.value, compactPhrase) {
			continue
		}
		index := len(scan.value) - len(compactPhrase)
		candidate := scan.offsets[index]
		if start < 0 || candidate < start {
			start = candidate
		}
	}
	if start < 0 {
		return prefix
	}
	return strings.TrimRightFunc(prefix[:start], isIgnoredAdRune)
}

func trimDanglingAdDecorationSuffix(line string) string {
	trimmed := strings.TrimSpace(line)
	last := lastRune(trimmed)
	if !unicode.Is(unicode.So, last) && !unicode.Is(unicode.Sk, last) {
		return line
	}
	trimmed = strings.TrimRightFunc(trimmed, func(value rune) bool {
		return unicode.Is(unicode.So, value) || unicode.Is(unicode.Sk, value) ||
			strings.ContainsRune("?？、·•‧∙…`´‘’ʹ", value)
	})
	trimmed = strings.TrimRightFunc(trimmed, unicode.IsSpace)
	if trimmed == "" {
		return ""
	}
	return trimmed
}

func compactAdLine(value string) compactAdText {
	var builder strings.Builder
	builder.Grow(len(value))
	offsets := make([]int, 0, len(value))
	obfuscated := false

	for index, original := range value {
		// Unified ideographs in this block have no case, width or NFD
		// mapping. Keep the original UTF-8 byte positions for ad removal.
		if original >= 0x4e00 && original <= 0x9fff || original == '。' {
			builder.WriteRune(original)
			offsets = append(offsets, index, index, index)
			continue
		}
		if original < utf8.RuneSelf {
			r := unicode.ToLower(original)
			ignored := isIgnoredAdRune(r)
			if r != original || ignored && !unicode.IsSpace(r) {
				obfuscated = true
			}
			if !ignored {
				builder.WriteByte(byte(r))
				offsets = append(offsets, index)
			}
			continue
		}
		folded := width.Fold.String(string(original))
		if folded != string(original) {
			obfuscated = true
		}
		for _, current := range folded {
			for _, normalized := range normalizeAdRunes(current) {
				if normalized != current {
					obfuscated = true
				}
				if isIgnoredAdRune(normalized) {
					if !unicode.IsSpace(normalized) {
						obfuscated = true
					}
					continue
				}
				before := builder.Len()
				builder.WriteRune(normalized)
				for byteIndex := before; byteIndex < builder.Len(); byteIndex++ {
					offsets = append(offsets, index)
				}
			}
		}
	}

	return compactAdText{value: builder.String(), offsets: offsets, obfuscated: obfuscated}
}

func normalizeAdRunes(value rune) []rune {
	value = unicode.ToLower(value)
	switch value {
	case '€', '¢', '©':
		return []rune{'c'}
	}
	decomposed := norm.NFD.String(string(value))
	normalized := make([]rune, 0, len(decomposed))
	for _, current := range decomposed {
		if unicode.Is(unicode.Mn, current) {
			continue
		}
		normalized = append(normalized, normalizeAdRune(current))
	}
	return normalized
}

func normalizeAdRune(value rune) rune {
	switch value {
	case '℃', '￠':
		return 'c'
	case '〇', '○', '◯':
		return 'o'
	case 'ℓ':
		return 'l'
	case 'а', 'α':
		return 'a'
	case 'в', 'β':
		return 'b'
	case 'с':
		return 'c'
	case 'ԁ', 'δ':
		return 'd'
	case 'е', 'ε', 'э':
		return 'e'
	case 'ɡ':
		return 'g'
	case 'н', 'һ':
		return 'h'
	case 'і', 'ι':
		return 'i'
	case 'ј':
		return 'j'
	case 'к', 'κ':
		return 'k'
	case 'ⅼ', 'λ':
		return 'l'
	case 'м', 'μ':
		return 'm'
	case 'о', 'ο', 'σ':
		return 'o'
	case 'р', 'ρ':
		return 'p'
	case 'ѕ':
		return 's'
	case 'т', 'τ':
		return 't'
	case 'υ':
		return 'u'
	case 'ν':
		return 'v'
	case 'ш', 'щ', 'ω':
		return 'w'
	case 'х', 'χ':
		return 'x'
	case 'у':
		return 'y'
	default:
		return value
	}
}

func isIgnoredAdRune(value rune) bool {
	if unicode.IsSpace(value) || unicode.Is(unicode.Cf, value) || unicode.Is(unicode.Mn, value) {
		return true
	}
	if unicode.Is(unicode.So, value) {
		return true
	}
	return strings.ContainsRune("?？、·•‧∙…`´‘’ʹ゛゜\\｜", value)
}

func inlineDecoratedAdMarkerRange(line string, scan compactAdText) (int, int, bool) {
	if scan.value == "" {
		return 0, 0, false
	}
	bestStart := -1
	bestEnd := -1
	for _, compactMarker := range adMarkers {
		index := strings.Index(scan.value, compactMarker)
		if index < 0 || !containsLetterOrDigit(scan.value[:index]) {
			continue
		}
		endIndex := index + len(compactMarker)
		suffix := scan.value[endIndex:]
		if !containsLetterOrDigit(suffix) || looksLikeAdContinuation(suffix) {
			continue
		}
		if endIndex <= 0 || endIndex-1 >= len(scan.offsets) ||
			index >= len(scan.offsets) {
			continue
		}
		start := scan.offsets[index]
		end := nextRuneOffset(line, scan.offsets[endIndex-1])
		start, end = expandAdDecorationRange(line, start, end)
		if start < 0 || end <= start || end > len(line) {
			continue
		}
		if utf8.RuneCountInString(line[start:end]) <= utf8.RuneCountInString(compactMarker) {
			continue
		}
		if bestStart < 0 || start < bestStart {
			bestStart = start
			bestEnd = end
		}
	}
	return bestStart, bestEnd, bestStart >= 0
}

func looksLikeAdContinuation(value string) bool {
	if adDomainSuffixRe.MatchString(value) || adObfuscatedEmailRe.MatchString(value) {
		return true
	}
	for _, prefix := range adURLPrefixes {
		if strings.Contains(value, prefix) {
			return true
		}
	}
	return strings.Contains(value, "邮箱") || strings.Contains(value, "郵箱")
}

func expandAdDecorationRange(line string, start, end int) (int, int) {
	for start > 0 {
		previous, size := utf8.DecodeLastRuneInString(line[:start])
		if !isIgnoredAdRune(previous) {
			break
		}
		start -= size
	}
	for end < len(line) {
		next, size := utf8.DecodeRuneInString(line[end:])
		if !isIgnoredAdRune(next) {
			break
		}
		end += size
	}
	return start, end
}

func removeAdEmailSpans(line string, scan compactAdText) string {
	ranges := adEmailRanges(line, scan)
	if len(ranges) == 0 {
		return line
	}

	var builder strings.Builder
	builder.Grow(len(line))
	cursor := 0
	trimTail := false
	for _, current := range ranges {
		if current.start < cursor || current.start < 0 || current.end > len(line) || current.end <= current.start {
			continue
		}
		builder.WriteString(line[cursor:current.start])
		cursor = current.end
		trimTail = current.end == len(line)
	}
	builder.WriteString(line[cursor:])
	result := builder.String()
	if trimTail {
		result = strings.TrimRightFunc(result, isDanglingAdRune)
	}
	return result
}

func adEmailRanges(line string, scan compactAdText) []adTextRange {
	if scan.value == "" {
		return nil
	}

	matches := adObfuscatedEmailRe.FindAllStringIndex(scan.value, -1)
	ranges := make([]adTextRange, 0, len(matches))
	for _, match := range matches {
		if match[0] >= len(scan.offsets) || match[1] <= 0 || match[1]-1 >= len(scan.offsets) {
			continue
		}
		start := scan.offsets[match[0]]
		leadStart := adEmailLeadStart(scan, match[0])
		if leadStart >= 0 {
			start = leadStart
		}
		end := nextRuneOffset(line, scan.offsets[match[1]-1])
		leading := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		if leadStart >= 0 || start == leading {
			end = len(line)
		}
		ranges = append(ranges, adTextRange{start: start, end: end})
	}
	return ranges
}

func nextRuneOffset(line string, start int) int {
	if start < 0 || start >= len(line) {
		return len(line)
	}
	_, size := utf8.DecodeRuneInString(line[start:])
	return start + size
}

func adEmailLeadStart(scan compactAdText, emailStart int) int {
	prefix := scan.value[:emailStart]
	start := -1
	for _, compactLead := range adEmailLeads {
		if compactLead == "" || !strings.HasSuffix(prefix, compactLead) {
			continue
		}
		index := len(prefix) - len(compactLead)
		candidate := scan.offsets[index]
		if start < 0 || candidate < start {
			start = candidate
		}
	}
	return start
}

func adMarkerOffset(scan compactAdText) int {
	if scan.value == "" {
		return -1
	}
	offset := -1
	for _, compactMarker := range adMarkers {
		index := strings.Index(scan.value, compactMarker)
		if index < 0 {
			continue
		}
		candidate := scan.offsets[index]
		if offset < 0 || candidate < offset {
			offset = candidate
		}
	}
	if contextual := adContextualMarkerOffset(scan); contextual >= 0 && (offset < 0 || contextual < offset) {
		offset = contextual
	}
	return offset
}

func adContextualMarkerOffset(scan compactAdText) int {
	for _, marker := range []string{"请记住"} {
		index := strings.Index(scan.value, marker)
		if index < 0 {
			continue
		}
		tail := scan.value[index:]
		if strings.Contains(tail, "邮箱") || strings.Contains(tail, "@") ||
			strings.Contains(tail, ".com") || strings.Contains(tail, ".me") {
			return scan.offsets[index]
		}
	}
	return -1
}

func adURLStart(scan compactAdText) int {
	if scan.value == "" {
		return -1
	}

	start := -1
	for _, prefix := range adURLPrefixes {
		index := strings.Index(scan.value, prefix)
		if index < 0 {
			continue
		}
		candidate := scan.offsets[index]
		if start < 0 || candidate < start {
			start = candidate
		}
	}
	if start >= 0 {
		return start
	}

	domain := adDomainSuffixRe.FindStringIndex(scan.value)
	if domain == nil && scan.obfuscated {
		domain = adBareDomainSuffixRe.FindStringIndex(scan.value)
	}
	if domain == nil {
		return -1
	}
	domainStart := domain[0]
	for domainStart > 0 && isDomainTextByte(scan.value[domainStart-1]) {
		domainStart--
	}
	return scan.offsets[domainStart]
}

func adTrailingSloganOffset(line string) int {
	trimmed := strings.TrimSpace(line)
	for _, slogan := range adTrailingSlogans {
		if !strings.HasSuffix(trimmed, slogan) {
			continue
		}
		index := len(trimmed) - len(slogan)
		before := strings.TrimRightFunc(trimmed[:index], unicode.IsSpace)
		if !strings.ContainsRune("。！？!?；;…", lastRune(before)) {
			continue
		}
		leading := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
		return leading + index
	}
	return -1
}

func isDomainTextByte(value byte) bool {
	return value >= 'a' && value <= 'z' ||
		value >= '0' && value <= '9' ||
		value == '-' || value == '.'
}

func isDanglingAdRune(value rune) bool {
	if unicode.IsSpace(value) || unicode.Is(unicode.Cf, value) {
		return true
	}
	return strings.ContainsRune("?？·•‧∙…`´‘’ʹ>》」』『「【（(.-—_|\\/=", value)
}

func containsLetterOrDigit(value string) bool {
	for _, current := range value {
		if unicode.IsLetter(current) || unicode.IsDigit(current) {
			return true
		}
	}
	return false
}

func lastRune(value string) rune {
	last, _ := utf8.DecodeLastRuneInString(value)
	return last
}
