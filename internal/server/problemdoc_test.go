package server

import (
	"net/http"
	"strings"
	"testing"

	"coderoom/internal/store"
)

// A 洛谷-style Markdown statement, which is the shape most of these files have.
func TestParseMarkdownStatement(t *testing.T) {
	doc := "# A+B Problem\n" +
		"\n" +
		"## 题目描述\n" +
		"\n" +
		"给定两个整数 $a$ 和 $b$，求它们的和。\n" +
		"\n" +
		"## 输入格式\n" +
		"\n" +
		"一行两个整数 a b。\n" +
		"\n" +
		"## 输出格式\n" +
		"\n" +
		"一行一个整数，表示 a+b。\n" +
		"\n" +
		"## 样例输入 #1\n" +
		"\n" +
		"```\n1 2\n```\n" +
		"\n" +
		"## 样例输出 #1\n" +
		"\n" +
		"```\n3\n```\n" +
		"\n" +
		"## 说明/提示\n" +
		"\n" +
		"对于 100% 的数据，$|a|,|b| \\le 10^9$。\n"

	got := parseProblemDoc(doc, "ab.md")
	p := got.Problem
	if p.Title != "A+B Problem" {
		t.Errorf("标题 = %q", p.Title)
	}
	if !strings.Contains(p.DescriptionMD, "求它们的和") {
		t.Errorf("题面 = %q", p.DescriptionMD)
	}
	if p.InputDesc != "一行两个整数 a b。" {
		t.Errorf("输入格式 = %q", p.InputDesc)
	}
	if p.OutputDesc != "一行一个整数，表示 a+b。" {
		t.Errorf("输出格式 = %q", p.OutputDesc)
	}
	if len(p.Samples) != 1 || p.Samples[0].Input != "1 2" || p.Samples[0].Output != "3" {
		t.Errorf("样例 = %+v", p.Samples)
	}
	// 说明/提示 is not a field, so it must survive in the statement, heading
	// and all - nothing in the file may be dropped.
	if !strings.Contains(p.DescriptionMD, "说明/提示") ||
		!strings.Contains(p.DescriptionMD, "10^9") {
		t.Errorf("提示那一节丢了: %q", p.DescriptionMD)
	}
}

// A plain .txt with 【】 labels, which is what 一本通 and school handouts use.
func TestParsePlainTextStatement(t *testing.T) {
	doc := "最大公约数\n" +
		"\n" +
		"【问题描述】\n" +
		"求两个正整数的最大公约数。\n" +
		"\n" +
		"【输入】\n" +
		"两个正整数 a b。\n" +
		"\n" +
		"【输出】\n" +
		"一个整数。\n" +
		"\n" +
		"【样例输入】\n" +
		"12 18\n" +
		"\n" +
		"【样例输出】\n" +
		"6\n"

	got := parseProblemDoc(doc, "gcd.txt")
	p := got.Problem
	if p.Title != "最大公约数" {
		t.Errorf("标题 = %q", p.Title)
	}
	if p.InputDesc != "两个正整数 a b。" || p.OutputDesc != "一个整数。" {
		t.Errorf("输入/输出 = %q / %q", p.InputDesc, p.OutputDesc)
	}
	if len(p.Samples) != 1 || p.Samples[0].Input != "12 18" || p.Samples[0].Output != "6" {
		t.Errorf("样例 = %+v", p.Samples)
	}
	if !strings.Contains(p.DescriptionMD, "最大公约数") {
		t.Errorf("题面 = %q", p.DescriptionMD)
	}
}

// 「输入格式：」 on its own line, with nothing after the colon.
func TestParseColonLabels(t *testing.T) {
	doc := "题目：平均数\n\n输入格式：\nn 个整数\n\n输出格式：\n平均值\n\n样例输入：\n3\n1 2 3\n\n样例输出：\n2\n"
	p := parseProblemDoc(doc, "avg.txt").Problem
	if p.InputDesc != "n 个整数" || p.OutputDesc != "平均值" {
		t.Errorf("输入/输出 = %q / %q", p.InputDesc, p.OutputDesc)
	}
	if len(p.Samples) != 1 || p.Samples[0].Input != "3\n1 2 3" {
		t.Errorf("样例 = %+v", p.Samples)
	}
}

func TestParseMultipleSamples(t *testing.T) {
	doc := "# 多样例\n\n## 样例输入1\n1\n\n## 样例输出1\n2\n\n## 样例输入2\n3\n\n## 样例输出2\n6\n" +
		"\n## 样例说明\n第一组很小\n"
	got := parseProblemDoc(doc, "x.md")
	p := got.Problem
	if len(p.Samples) != 2 {
		t.Fatalf("样例 %d 组: %+v", len(p.Samples), p.Samples)
	}
	if p.Samples[0].Input != "1" || p.Samples[0].Output != "2" ||
		p.Samples[1].Input != "3" || p.Samples[1].Output != "6" {
		t.Errorf("样例配对错了: %+v", p.Samples)
	}
	if p.Samples[0].Note != "第一组很小" {
		t.Errorf("样例说明没有挂到第一组: %+v", p.Samples[0])
	}
}

func TestParseUnpairedSampleIsReported(t *testing.T) {
	doc := "# x\n\n## 样例输入\n1\n\n## 样例输出\n2\n\n## 样例输出\n3\n"
	got := parseProblemDoc(doc, "x.md")
	if len(got.Problem.Samples) != 1 {
		t.Errorf("样例 = %+v", got.Problem.Samples)
	}
	if len(got.Notes) == 0 || !strings.Contains(strings.Join(got.Notes, " "), "多") {
		t.Errorf("多出来的样例输出没有被提出来: %v", got.Notes)
	}
}

func TestParseLimits(t *testing.T) {
	for _, tc := range []struct {
		doc    string
		wantMS int
		wantMB int
	}{
		{"# x\n\n## 时间限制\n1 秒\n\n## 内存限制\n256MB\n", 1000, 256},
		{"# x\n\n## 时间限制\n2000ms\n", 2000, 256},
		{"# x\n\n时间限制：1.5 秒\n", 1500, 256},
		{"# x\n\n## 内存限制\n1GB\n", 1000, 1024},
	} {
		p := parseProblemDoc(tc.doc, "x.md").Problem
		if p.TimeLimitMS != tc.wantMS || p.MemoryLimitMB != tc.wantMB {
			t.Errorf("%q -> %dms/%dMB，想要 %dms/%dMB",
				tc.doc, p.TimeLimitMS, p.MemoryLimitMB, tc.wantMS, tc.wantMB)
		}
	}
}

// A limits heading whose body says nothing parseable must keep the defaults
// and keep the text, not invent a limit from half a line.
func TestParseUnreadableLimitsKeepsText(t *testing.T) {
	doc := "# x\n\n## 时间限制\n见下表\n"
	got := parseProblemDoc(doc, "x.md")
	p := got.Problem
	if p.TimeLimitMS != 1000 {
		t.Errorf("时限被瞎猜成了 %d", p.TimeLimitMS)
	}
	if !strings.Contains(p.DescriptionMD, "见下表") {
		t.Errorf("读不懂的那一节丢了: %q", p.DescriptionMD)
	}
}

// A file with no headings at all is a valid outcome, not a failure - but it
// has to be said, or the teacher sees an empty editor and no explanation.
func TestParseUnstructuredFile(t *testing.T) {
	doc := "这是一道很随意的题目，描述写在一整段里，没有任何小标题。\n请输出 Hello。\n"
	got := parseProblemDoc(doc, "随便写的.txt")
	if got.Problem.Title != "随便写的" {
		t.Errorf("标题应该取文件名: %q", got.Problem.Title)
	}
	if !strings.Contains(got.Problem.DescriptionMD, "没有任何小标题") {
		t.Errorf("题面 = %q", got.Problem.DescriptionMD)
	}
	if len(got.Notes) == 0 {
		t.Error("没认出小标题这件事应该说出来")
	}
}

// A heading-looking line inside a code fence is sample data, not a heading.
func TestParseIgnoresHeadingsInsideCodeFences(t *testing.T) {
	doc := "# x\n\n## 样例输入\n```\n## 输出格式\n3\n```\n\n## 样例输出\n6\n"
	p := parseProblemDoc(doc, "x.md").Problem
	if p.OutputDesc != "" {
		t.Errorf("代码块里的「## 输出格式」被当成了小标题: %q", p.OutputDesc)
	}
	if len(p.Samples) != 1 || p.Samples[0].Input != "## 输出格式\n3" {
		t.Errorf("样例 = %+v", p.Samples)
	}
}

// Everything in the file ends up somewhere. This is the property that keeps a
// wrong guess from being a data loss.
func TestParseLosesNothing(t *testing.T) {
	doc := "# 标题行\n\n## 题目描述\n描述内容\n\n## 某个没听过的小标题\n奇怪内容\n\n" +
		"## 输入格式\n输入内容\n\n## 输出格式\n输出内容\n\n## 样例输入\n样例输入内容\n\n" +
		"## 样例输出\n样例输出内容\n\n## 数据范围\n范围内容\n"
	got := parseProblemDoc(doc, "x.md")
	p := got.Problem
	all := strings.Join([]string{
		p.Title, p.DescriptionMD, p.InputDesc, p.OutputDesc,
	}, "\n")
	for _, s := range p.Samples {
		all += "\n" + s.Input + "\n" + s.Output + "\n" + s.Note
	}
	for _, want := range []string{
		"标题行", "描述内容", "某个没听过的小标题", "奇怪内容",
		"输入内容", "输出内容", "样例输入内容", "样例输出内容", "数据范围", "范围内容",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("%q 在导入后不见了", want)
		}
	}
}

func TestParseReportsWhatItRecognised(t *testing.T) {
	doc := "# T\n\n## 输入格式\na\n\n## 输出格式\nb\n\n## 样例输入\n1\n\n## 样例输出\n2\n"
	got := parseProblemDoc(doc, "x.md")
	joined := strings.Join(got.Recognised, " | ")
	for _, want := range []string{"标题", "输入格式", "输出格式", "样例"} {
		if !strings.Contains(joined, want) {
			t.Errorf("没有报告认出了 %s: %v", want, got.Recognised)
		}
	}
}

func TestTitleFromFilename(t *testing.T) {
	for in, want := range map[string]string{
		"a.md": "a", "题目/B.TXT": "B", `C:\x\甲.markdown`: "甲",
		"无扩展名": "无扩展名", "": "未命名题目",
	} {
		if got := titleFromFilename(in); got != want {
			t.Errorf("titleFromFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

// A long opening paragraph must not be mistaken for a title.
func TestLongFirstLineIsNotATitle(t *testing.T) {
	long := strings.Repeat("很长的一句话", 20)
	got := parseProblemDoc(long+"\n", "f.txt")
	if got.Problem.Title != "f" {
		t.Errorf("标题 = %q，应该退回文件名", got.Problem.Title)
	}
	if !strings.Contains(got.Problem.DescriptionMD, "很长的一句话") {
		t.Error("那段话应该留在题面里")
	}
}

// --------------------------------------------------------------- endpoint

// The parse must not save anything: it fills the editor, and 保存 is what
// creates the problem. A parse that created it would make a wrong guess into
// a wrong problem in the bank.
func TestParseDocSavesNothing(t *testing.T) {
	h := newHarness(t)
	var got parsedDoc
	status, raw := h.do(http.MethodPost, "/api/teacher/problems/parse-doc", map[string]any{
		"filename": "ab.md",
		"text":     "# A+B\n\n## 输入格式\n两个整数\n\n## 样例输入\n1 2\n\n## 样例输出\n3\n",
	}, true)
	h.mustJSON(status, raw, &got)

	if got.Problem.Title != "A+B" || got.Problem.InputDesc != "两个整数" {
		t.Errorf("解析结果 = %+v", got.Problem)
	}
	if len(got.Problem.Samples) != 1 {
		t.Errorf("样例 = %+v", got.Problem.Samples)
	}
	if got.Problem.ID != 0 {
		t.Errorf("解析不该分配 ID: %d", got.Problem.ID)
	}

	var list []store.Problem
	status, raw = h.do(http.MethodGet, "/api/teacher/problems", nil, true)
	h.mustJSON(status, raw, &list)
	if len(list) != 0 {
		t.Errorf("解析把题目写进题库了: %d 道", len(list))
	}
}

func TestParseDocRejectsEmptyAndHuge(t *testing.T) {
	h := newHarness(t)
	if status, _ := h.do(http.MethodPost, "/api/teacher/problems/parse-doc",
		map[string]any{"filename": "x.md", "text": "   \n\n"}, true); status != http.StatusBadRequest {
		t.Errorf("空文件被接受了: HTTP %d", status)
	}
	big := strings.Repeat("x", maxDocBytes+1)
	if status, _ := h.do(http.MethodPost, "/api/teacher/problems/parse-doc",
		map[string]any{"filename": "x.md", "text": big}, true); status != http.StatusBadRequest {
		t.Errorf("超大文件被接受了: HTTP %d", status)
	}
}

// The browser says which encoding it had to fall back to; the server passes
// that on so the teacher can check for mojibake before saving.
func TestParseDocReportsEncodingFallback(t *testing.T) {
	h := newHarness(t)
	var got parsedDoc
	status, raw := h.do(http.MethodPost, "/api/teacher/problems/parse-doc", map[string]any{
		"filename": "x.txt", "text": "# 甲\n", "encoding": "gb18030",
	}, true)
	h.mustJSON(status, raw, &got)
	if !strings.Contains(strings.Join(got.Notes, " "), "gb18030") {
		t.Errorf("没有说明用了哪种编码: %v", got.Notes)
	}
}

// A limits line sitting after the last sample must not become part of the
// sample. Found on a real Windows machine: 【样例输出】 was the last heading,
// so everything after it - including 「时间限制：2 秒，内存限制：128MB」 - was
// taken as the expected output, which is text students are shown.
func TestTrailingLimitLineStaysOutOfSamples(t *testing.T) {
	doc := "最大公约数\n\n【样例输入】\n12 18\n\n【样例输出】\n6\n\n时间限制：2 秒，内存限制：128MB\n"
	got := parseProblemDoc(doc, "gcd.txt")
	p := got.Problem
	if len(p.Samples) != 1 {
		t.Fatalf("样例 = %+v", p.Samples)
	}
	if p.Samples[0].Output != "6" {
		t.Errorf("样例输出被掺进了别的东西: %q", p.Samples[0].Output)
	}
	if p.TimeLimitMS != 2000 || p.MemoryLimitMB != 128 {
		t.Errorf("限制没读出来: %dms/%dMB", p.TimeLimitMS, p.MemoryLimitMB)
	}
	// The first line is the title, so 题面 is legitimately empty here; what
	// matters is that nothing was swept up with the limits line.
	if p.Title != "最大公约数" {
		t.Errorf("标题 = %q", p.Title)
	}
	if strings.Contains(p.DescriptionMD, "时间限制") {
		t.Errorf("限制行已经进了字段，不该又在题面里留一份: %q", p.DescriptionMD)
	}
}

// The same line when it cannot be parsed is prose, and stays prose - it must
// not become an empty metadata section or sprout a heading.
func TestUnparseableLimitLineStaysProse(t *testing.T) {
	doc := "# x\n\n## 题目描述\n正文\n\n时间限制见下表，视数据规模而定\n"
	got := parseProblemDoc(doc, "x.md")
	if got.Problem.TimeLimitMS != 1000 {
		t.Errorf("时限被瞎猜成了 %d", got.Problem.TimeLimitMS)
	}
	if !strings.Contains(got.Problem.DescriptionMD, "时间限制见下表") {
		t.Errorf("那句话丢了: %q", got.Problem.DescriptionMD)
	}
	if strings.Contains(got.Problem.DescriptionMD, "## 时间限制见下表") {
		t.Errorf("一句普通的话被加上了小标题: %q", got.Problem.DescriptionMD)
	}
}

// A limits line in the middle must not swallow the section after it either.
func TestLimitLineMidDocumentKeepsFollowingSection(t *testing.T) {
	doc := "# x\n\n时间限制：1 秒\n\n## 输入格式\n两个整数\n\n## 样例输入\n1 2\n\n## 样例输出\n3\n"
	p := parseProblemDoc(doc, "x.md").Problem
	if p.TimeLimitMS != 1000 {
		t.Errorf("时限 = %d", p.TimeLimitMS)
	}
	if p.InputDesc != "两个整数" {
		t.Errorf("限制行后面那一节被吞了: %q", p.InputDesc)
	}
	if len(p.Samples) != 1 || p.Samples[0].Output != "3" {
		t.Errorf("样例 = %+v", p.Samples)
	}
}

// A limit mentioned inside a sentence is prose and stays prose, but the number
// is still worth reading out of it.
func TestLimitInsideASentenceIsReadButKept(t *testing.T) {
	doc := "# x\n\n## 题目描述\n本题时间限制 3 秒，请注意常数因子。\n"
	got := parseProblemDoc(doc, "x.md")
	if got.Problem.TimeLimitMS != 3000 {
		t.Errorf("时限 = %d, want 3000", got.Problem.TimeLimitMS)
	}
	if !strings.Contains(got.Problem.DescriptionMD, "请注意常数因子") {
		t.Errorf("那句话被吃掉了: %q", got.Problem.DescriptionMD)
	}
}
