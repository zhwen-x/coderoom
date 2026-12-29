package server

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// Turning one Markdown or plain-text file into a problem.
//
// The thing a teacher actually has is a statement someone wrote in Word or on
// 洛谷 and saved as .md or .txt, and the headings in it are conventional:
// 题目描述 / 输入格式 / 输出格式 / 样例输入 / 样例输出. Splitting on those is
// the whole feature - it is the difference between "import" and "paste into
// the 题面 box and then cut it up by hand".
//
// The parse never saves anything. It fills the problem editor and the teacher
// presses 保存, so a heading this file guessed wrong costs one glance rather
// than a wrong problem in the bank. That is also why it guesses at all: with a
// human check in front of it, a useful guess beats a timid one.
//
// Two rules keep it honest:
//
//   - Nothing is dropped. Every line of the file ends up either in a field it
//     was recognised as, or in 题面 - including headings this file has never
//     heard of, which keep their heading so the structure survives.
//   - What it recognised is reported, so the teacher knows which fields to
//     check rather than having to diff the whole thing.

// docSection is one labelled block of the document.
type docSection struct {
	kind  string // "" for the lead-in, otherwise a key from docLabels
	title string // the heading as written, for sections put back into 题面
	body  []string
}

// Section kinds.
const (
	secDescription = "description"
	secInput       = "input"
	secOutput      = "output"
	secSampleIn    = "sample_in"
	secSampleOut   = "sample_out"
	secSampleNote  = "sample_note"
	secHint        = "hint"
	secTitle       = "title"
	secLimits      = "limits"
)

// docLabels maps a normalised heading to a section kind.
//
// The spellings are the ones that actually turn up in Chinese problem sets
// (洛谷, 一本通, NOI, HUSTOJ) plus the English equivalents. A heading not in
// here is not an error - it keeps its text and goes into 题面.
var docLabels = map[string]string{
	"题目描述": secDescription, "问题描述": secDescription, "题目大意": secDescription,
	"描述": secDescription, "题目": secDescription, "description": secDescription,
	"problem description": secDescription,

	"输入格式": secInput, "输入描述": secInput, "输入": secInput, "输入说明": secInput,
	"input": secInput, "input format": secInput, "输入数据": secInput,

	"输出格式": secOutput, "输出描述": secOutput, "输出": secOutput, "输出说明": secOutput,
	"output": secOutput, "output format": secOutput, "输出数据": secOutput,

	"样例输入": secSampleIn, "输入样例": secSampleIn, "样例输入数据": secSampleIn,
	"sample input": secSampleIn, "输入示例": secSampleIn,

	"样例输出": secSampleOut, "输出样例": secSampleOut, "样例输出数据": secSampleOut,
	"sample output": secSampleOut, "输出示例": secSampleOut,

	"样例说明": secSampleNote, "样例解释": secSampleNote, "sample explanation": secSampleNote,

	"提示": secHint, "说明": secHint, "数据范围": secHint, "数据规模": secHint,
	"数据规模与约定": secHint, "备注": secHint, "hint": secHint, "note": secHint,
	"约定": secHint, "限制": secHint,

	"题目名称": secTitle, "标题": secTitle, "title": secTitle,

	"时间限制": secLimits, "内存限制": secLimits, "空间限制": secLimits,
	"time limit": secLimits, "memory limit": secLimits,
}

// headingText strips the decoration a heading may wear and returns the bare
// text, or "" when the line is not a heading at all.
//
// One rule for both formats on purpose. A Markdown "## 输入格式" and a plain
// text "【输入格式】" differ only in decoration, so stripping the decoration
// first means .md and .txt need no separate parsers - which is the only way the
// two stay consistent as labels get added.
var (
	atxRe     = regexp.MustCompile(`^\s{0,3}(#{1,6})\s*(.*?)\s*#*\s*$`)
	bracketRe = regexp.MustCompile(`^\s*[【\[（(]\s*(.*?)\s*[】\]）)]\s*[:：]?\s*$`)
	boldRe    = regexp.MustCompile(`^\s*\*{1,2}\s*(.*?)\s*\*{1,2}\s*[:：]?\s*$`)
	plainRe   = regexp.MustCompile(`^\s*(.*?)\s*[:：]\s*$`)
)

func headingText(line string) (text string, isMarkdownHeading bool) {
	if m := atxRe.FindStringSubmatch(line); m != nil {
		return strings.TrimSpace(m[2]), true
	}
	if m := bracketRe.FindStringSubmatch(line); m != nil {
		return m[1], false
	}
	if m := boldRe.FindStringSubmatch(line); m != nil {
		return m[1], false
	}
	// "输入格式：" with nothing after the colon. Only when short, so a
	// sentence that happens to end in a colon is not mistaken for a heading.
	if m := plainRe.FindStringSubmatch(line); m != nil &&
		utf8.RuneCountInString(m[1]) > 0 && utf8.RuneCountInString(m[1]) <= 16 {
		return m[1], false
	}
	return "", false
}

// labelKind normalises a heading and looks it up.
//
// The trailing digits are what make 样例输入1 / 样例输入 2 work, and they have
// to go before the lookup rather than after: a table of every label crossed
// with every number is a table nobody will keep correct.
func labelKind(text string) string {
	t := strings.TrimSpace(text)
	// Until stable: 「样例输入 #1」 needs the digits off before the final "#"
	// becomes trimmable, and doing it in one pass leaves whichever of the two
	// happens to be on the outside.
	for {
		before := t
		t = strings.Trim(t, " \t:：#*【】[]()（）")
		t = strings.TrimRight(t, "0123456789０１２３４５６７８９")
		t = strings.TrimSpace(t)
		if t == before {
			break
		}
	}
	t = strings.ReplaceAll(t, "　", " ")
	if utf8.RuneCountInString(t) > 20 {
		return ""
	}
	return docLabels[strings.ToLower(t)]
}

// splitSections walks the document once, cutting it at every recognised
// heading and keeping everything else as body text.
func splitSections(lines []string) []docSection {
	out := []docSection{{}}
	inFence := false
	for _, line := range lines {
		// A fenced code block can contain anything, including a line that
		// looks exactly like a heading. Sample data pasted as a code fence is
		// the normal case, so this matters.
		if strings.HasPrefix(strings.TrimSpace(line), "```") ||
			strings.HasPrefix(strings.TrimSpace(line), "~~~") {
			inFence = !inFence
			out[len(out)-1].body = append(out[len(out)-1].body, line)
			continue
		}
		if !inFence {
			// A standalone 「时间限制：2 秒，内存限制：128MB」 is metadata, not
			// content, so it ends the section it follows. Without this it is
			// just more text in whatever came before - and when what came
			// before is 【样例输出】, the limits line ends up inside the sample
			// data, where a stray line is not a cosmetic problem: that text is
			// shown to students as the expected output.
			if isLimitLine(line) {
				out = append(out, docSection{kind: secLimits, body: []string{line}})
				out = append(out, docSection{})
				continue
			}
			if text, _ := headingText(line); text != "" {
				if kind := labelKind(text); kind != "" {
					out = append(out, docSection{kind: kind, title: text})
					continue
				}
				// An unknown heading starts its own block so that the text
				// under it stays with it when both go back into 题面.
				if _, isMD := headingText(line); isMD {
					out = append(out, docSection{title: line})
					continue
				}
			}
		}
		out[len(out)-1].body = append(out[len(out)-1].body, line)
	}
	return out
}

// isLimitLine reports whether a whole line is nothing but a limits
// declaration. It has to parse to a real number, so 「时间限制见下表」 stays
// prose rather than becoming an empty metadata section.
func isLimitLine(line string) bool {
	t := strings.TrimSpace(line)
	t = strings.Trim(t, "#*>-　 ")
	if t == "" || utf8.RuneCountInString(t) > 40 {
		return false
	}
	lower := strings.ToLower(t)
	hasLabel := false
	for _, k := range []string{"时间限制", "内存限制", "空间限制", "time limit", "memory limit"} {
		if strings.HasPrefix(lower, k) {
			hasLabel = true
			break
		}
	}
	if !hasLabel {
		return false
	}
	ms, mb := parseLimits(lower)
	return ms > 0 || mb > 0
}

// trimBlank removes leading and trailing blank lines// trimBlank removes leading and trailing blank lines, which every section
// collects from the blank line that separated it from the heading.
func trimBlank(lines []string) []string {
	i, j := 0, len(lines)
	for i < j && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	for j > i && strings.TrimSpace(lines[j-1]) == "" {
		j--
	}
	return lines[i:j]
}

func joinLines(lines []string) string {
	return strings.Join(trimBlank(lines), "\n")
}

// undecorate strips a code fence or blockquote from sample data, which is
// where problem sets usually put it.
func undecorate(lines []string) string {
	lines = trimBlank(lines)
	if len(lines) >= 2 {
		first := strings.TrimSpace(lines[0])
		last := strings.TrimSpace(lines[len(lines)-1])
		fenced := (strings.HasPrefix(first, "```") && strings.HasPrefix(last, "```")) ||
			(strings.HasPrefix(first, "~~~") && strings.HasPrefix(last, "~~~"))
		if fenced {
			lines = trimBlank(lines[1 : len(lines)-1])
		}
	}
	// A whole block indented as a Markdown code block: drop the common
	// indentation rather than carry it into the test data.
	allQuoted := len(lines) > 0
	for _, l := range lines {
		if strings.TrimSpace(l) != "" && !strings.HasPrefix(l, ">") {
			allQuoted = false
			break
		}
	}
	if allQuoted {
		for i, l := range lines {
			lines[i] = strings.TrimPrefix(strings.TrimPrefix(l, ">"), " ")
		}
	}
	return strings.Join(lines, "\n")
}

var (
	timeRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(ms|毫秒|秒|sec\b|seconds?\b|s\b)`)
	// Spelled-out units first, and a bare k/m/g only at a word boundary:
	// without that, "2000ms" matches "2000m" and a two-second time limit
	// becomes a 2000MB memory limit.
	memFullRe  = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*(kb|mb|gb|兆)`)
	memShortRe = regexp.MustCompile(`(?i)(\d+(?:\.\d+)?)\s*([kmg])\b`)
	// The inline form, "时间限制：1 秒" on one line with the value after the
	// colon, which is not a heading and so never becomes a section.
	limitLineRe = regexp.MustCompile(`(?m)^.*(时间限制|内存限制|空间限制|time limit|memory limit).*$`)
)

// parseLimits reads "时间限制：1 秒" and "内存限制：256MB" out of a limits
// section. Returns zero for whatever is not there, so the caller keeps its
// defaults rather than inventing a limit from a half-read line.
func parseLimits(text string) (ms, mb int) {
	lower := strings.ToLower(text)
	if m := timeRe.FindStringSubmatch(lower); m != nil {
		v, _ := strconv.ParseFloat(m[1], 64)
		switch m[2] {
		case "ms", "毫秒":
			ms = int(v)
		default:
			ms = int(v * 1000)
		}
	}
	m := memFullRe.FindStringSubmatch(lower)
	if m == nil {
		m = memShortRe.FindStringSubmatch(lower)
	}
	if m != nil {
		v, _ := strconv.ParseFloat(m[1], 64)
		switch m[2] {
		case "kb", "k":
			mb = int(v / 1024)
		case "gb", "g":
			mb = int(v * 1024)
		default:
			mb = int(v)
		}
	}
	return ms, mb
}

// parsedDoc is what the parse hands back: a problem the teacher has not saved
// yet, plus what the parse managed to recognise.
type parsedDoc struct {
	Problem store.Problem `json:"problem"`
	// Recognised names the fields that came from a heading, so the teacher
	// knows which boxes to check. Empty means the whole file went into 题面,
	// which is a perfectly good outcome for a file with no headings - it just
	// has to be said rather than looking like a failed import.
	Recognised []string `json:"recognised"`
	Notes      []string `json:"notes"`
}

// parseProblemDoc turns one Markdown or text document into a problem draft.
func parseProblemDoc(text, filename string) parsedDoc {
	text = strings.TrimPrefix(text, "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")

	var out parsedDoc
	p := &out.Problem
	p.TimeLimitMS = 1000
	p.MemoryLimitMB = 256
	p.Difficulty = 2
	p.ScoreMode = store.ScoreModeSum
	p.Samples = []protocol.Sample{}
	p.Tags = []string{}

	// The leading H1 is taken as the title before anything is split, because
	// splitSections gives an unrecognised heading a section of its own - so by
	// the time the sections exist, the title line is no longer at the front of
	// the document, it is a section like any other.
	titleFrom := ""
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if m := atxRe.FindStringSubmatch(line); m != nil && len(m[1]) == 1 {
			if t := strings.TrimSpace(m[2]); t != "" && labelKind(t) == "" {
				p.Title = t
				titleFrom = "一级标题"
				lines = append(append([]string{}, lines[:i]...), lines[i+1:]...)
			}
		}
		break
	}

	sections := splitSections(lines)
	var leadIn []string
	if len(sections) > 0 {
		leadIn = trimBlank(sections[0].body)
	}
	if p.Title == "" && len(leadIn) > 0 {
		// A plain .txt usually opens with the title on its own line. Only when
		// it is short and followed by a blank line or a heading, so a file
		// that starts straight into prose does not donate its first paragraph
		// as the title.
		first := strings.TrimSpace(leadIn[0])
		standalone := len(leadIn) == 1 || strings.TrimSpace(leadIn[1]) == ""
		if standalone && first != "" && utf8.RuneCountInString(first) <= 50 &&
			headingTextIsPlain(leadIn[0]) {
			p.Title = first
			titleFrom = "首行"
			leadIn = trimBlank(leadIn[1:])
		}
	}

	var desc []string
	desc = append(desc, leadIn...)
	var sampleIn, sampleOut, sampleNote []string
	limitsSeen := false

	for _, sec := range sections[1:] {
		body := trimBlank(sec.body)
		switch sec.kind {
		case secTitle:
			if p.Title == "" && len(body) > 0 {
				p.Title = strings.TrimSpace(body[0])
				titleFrom = sec.title
			} else {
				desc = appendSection(desc, sec)
			}
		case secDescription:
			desc = append(desc, body...)
			out.Recognised = append(out.Recognised, "题目描述 → 题面")
		case secInput:
			p.InputDesc = joinLines(body)
			out.Recognised = append(out.Recognised, "输入格式")
		case secOutput:
			p.OutputDesc = joinLines(body)
			out.Recognised = append(out.Recognised, "输出格式")
		case secSampleIn:
			sampleIn = append(sampleIn, undecorate(body))
		case secSampleOut:
			sampleOut = append(sampleOut, undecorate(body))
		case secSampleNote:
			sampleNote = append(sampleNote, joinLines(body))
		case secLimits:
			ms, mb := parseLimits(strings.Join(body, "\n") + " " + sec.title)
			if ms > 0 {
				p.TimeLimitMS = ms
				out.Recognised = append(out.Recognised, fmt.Sprintf("时限 %dms", ms))
			}
			if mb > 0 {
				p.MemoryLimitMB = mb
				out.Recognised = append(out.Recognised, fmt.Sprintf("内存 %dMB", mb))
			}
			if ms == 0 && mb == 0 {
				desc = appendSection(desc, sec)
			} else {
				limitsSeen = true
			}
		default:
			// 提示 / 数据范围 / anything unrecognised: keep it, heading and
			// all, in 题面. Nothing in the file is thrown away.
			desc = appendSection(desc, sec)
		}
	}

	for i := range sampleIn {
		s := protocol.Sample{Input: sampleIn[i]}
		if i < len(sampleOut) {
			s.Output = sampleOut[i]
		}
		if i < len(sampleNote) {
			s.Note = sampleNote[i]
		}
		p.Samples = append(p.Samples, s)
	}
	if n := len(p.Samples); n > 0 {
		out.Recognised = append(out.Recognised, fmt.Sprintf("%d 组样例", n))
	}
	if len(sampleOut) > len(sampleIn) {
		out.Notes = append(out.Notes, fmt.Sprintf(
			"样例输出比样例输入多 %d 组，多出来的没有配对，请检查",
			len(sampleOut)-len(sampleIn)))
	}

	// A limit mentioned inside a longer sentence - 「本题时间限制 1 秒，注意
	// 常数」 - is prose, so isLimitLine leaves it alone and it stays in 题面
	// where it belongs. The numbers are still worth having, so they are read
	// out of it here. Only when nothing else supplied them: a document with a
	// proper limits line has already said what it means, and re-reading the
	// prose could overwrite it with a number from a different sentence.
	if !limitsSeen {
		for _, line := range limitLineRe.FindAllString(text, -1) {
			ms, mb := parseLimits(line)
			if ms > 0 {
				p.TimeLimitMS = ms
				out.Recognised = append(out.Recognised, fmt.Sprintf("时限 %dms", ms))
			}
			if mb > 0 {
				p.MemoryLimitMB = mb
				out.Recognised = append(out.Recognised, fmt.Sprintf("内存 %dMB", mb))
			}
		}
	}

	p.DescriptionMD = joinLines(desc)
	if p.Title == "" {
		p.Title = titleFromFilename(filename)
		titleFrom = "文件名"
	}
	fieldsFound := len(out.Recognised)
	if titleFrom != "" {
		out.Recognised = append([]string{"标题（取自" + titleFrom + "）"}, out.Recognised...)
	}
	if fieldsFound == 0 {
		out.Notes = append(out.Notes,
			"没有认出任何小标题，整份文件都放进了「题面」。"+
				"如果原文里有「输入格式」「样例输入」这样的小标题，检查一下是不是写在了同一行里。")
	}
	return out
}

// headingTextIsPlain reports whether a line is bare text rather than a
// heading, a list item or a table row - the shapes a title never has.
func headingTextIsPlain(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return false
	}
	switch t[0] {
	case '#', '-', '*', '>', '|', '+', '`':
		return false
	}
	return !strings.HasPrefix(t, "1.") && !strings.HasPrefix(t, "1、")
}

// appendSection puts a section back into 题面 with its heading intact.
func appendSection(desc []string, sec docSection) []string {
	if len(desc) > 0 {
		desc = append(desc, "")
	}
	if sec.title != "" {
		head := sec.title
		if _, isMD := headingText(head); !isMD && !strings.HasPrefix(strings.TrimSpace(head), "#") {
			head = "## " + strings.TrimSpace(head)
		}
		desc = append(desc, head, "")
	}
	return append(desc, trimBlank(sec.body)...)
}

func titleFromFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	for _, ext := range []string{".md", ".markdown", ".txt", ".text"} {
		if strings.HasSuffix(strings.ToLower(name), ext) {
			name = name[:len(name)-len(ext)]
			break
		}
	}
	if name = strings.TrimSpace(name); name != "" {
		return name
	}
	return "未命名题目"
}
