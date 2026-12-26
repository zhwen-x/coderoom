package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"coderoom/internal/store"
)

// zipOf builds an archive from a path -> contents map.
func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// postZip uploads a raw zip body, the way the browser hands fetch() a File.
func (h *harness) postZip(path string, body []byte) (int, []byte) {
	h.t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.ts.URL+path, bytes.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/zip")
	req.Header.Set("X-Admin-Token", "test-admin-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

func (h *harness) getZip(path string) (int, *zip.Reader) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.ts.URL+path, nil)
	req.Header.Set("X-Admin-Token", "test-admin-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, nil
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		h.t.Fatalf("导出的不是有效 zip: %v (%d 字节)", err, len(raw))
	}
	return res.StatusCode, zr
}

func zipNames(zr *zip.Reader) []string {
	out := make([]string, 0, len(zr.File))
	for _, f := range zr.File {
		out = append(out, f.Name)
	}
	return out
}

func zipRead(t *testing.T, zr *zip.Reader, name string) string {
	t.Helper()
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer rc.Close()
			b, _ := io.ReadAll(rc)
			return string(b)
		}
	}
	t.Fatalf("包里没有 %s，有的是 %v", name, zipNames(zr))
	return ""
}

// The test that matters most: everything a problem carries has to survive a
// round trip, because the whole feature is "move a bank to another machine".
func TestProblemPackageRoundTrip(t *testing.T) {
	h := newHarness(t)
	var p store.Problem
	status, raw := h.do(http.MethodPost, "/api/teacher/problems", map[string]any{
		"title": "甲 + 乙", "description_md": "# 题面\n求 a+b。\n",
		"input_desc": "两个整数", "output_desc": "它们的和",
		"samples":       []map[string]string{{"input": "1 2", "output": "3", "note": "样例说明"}},
		"time_limit_ms": 2500, "memory_limit_mb": 128,
		"difficulty": 4, "tags": []string{"入门", "数学"},
		"score_mode": "allornothing", "float_eps": 0.001,
	}, true)
	h.mustJSON(status, raw, &p)

	status, raw = h.do(http.MethodPut, "/api/teacher/problems/1/testcases", []map[string]any{
		{"input": "1 2\n", "output": "3\n", "score": 30, "is_sample": true},
		{"input": "4 5\n", "output": "9\n", "score": 70},
	}, true)
	h.mustJSON(status, raw, nil)

	status, zr := h.getZip("/api/teacher/problems/export.zip")
	if status != http.StatusOK {
		t.Fatalf("导出失败: HTTP %d", status)
	}
	dir := "甲 + 乙"
	if got := zipRead(t, zr, dir+"/题面.md"); got != "# 题面\n求 a+b。\n" {
		t.Errorf("题面.md = %q", got)
	}
	if got := zipRead(t, zr, dir+"/data/1.in"); got != "1 2\n" {
		t.Errorf("1.in = %q", got)
	}

	// Import it back into a fresh bank and compare field by field.
	h2 := newHarness(t)
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	status, raw = h2.postZip("/api/teacher/problems/import", zipBytesFrom(t, zr))
	h2.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入了 %d 道题，警告 %v", out.Count, out.Warnings)
	}

	var back store.Problem
	status, raw = h2.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h2.mustJSON(status, raw, &back)
	for _, c := range []struct {
		name      string
		got, want any
	}{
		{"title", back.Title, p.Title},
		{"description_md", back.DescriptionMD, p.DescriptionMD},
		{"input_desc", back.InputDesc, p.InputDesc},
		{"output_desc", back.OutputDesc, p.OutputDesc},
		{"time_limit_ms", back.TimeLimitMS, p.TimeLimitMS},
		{"memory_limit_mb", back.MemoryLimitMB, p.MemoryLimitMB},
		{"difficulty", back.Difficulty, p.Difficulty},
		{"score_mode", back.ScoreMode, p.ScoreMode},
		{"float_eps", back.FloatEps, p.FloatEps},
	} {
		if fmt.Sprint(c.got) != fmt.Sprint(c.want) {
			t.Errorf("%s 没round-trip: %v != %v", c.name, c.got, c.want)
		}
	}
	if strings.Join(back.Tags, ",") != "入门,数学" {
		t.Errorf("tags = %v", back.Tags)
	}
	if len(back.Samples) != 1 || back.Samples[0].Note != "样例说明" {
		t.Errorf("samples = %+v", back.Samples)
	}

	var cases []testcaseView
	status, raw = h2.do(http.MethodGet, "/api/teacher/problems/1/testcases", nil, true)
	h2.mustJSON(status, raw, &cases)
	if len(cases) != 2 {
		t.Fatalf("测试点 %d 个", len(cases))
	}
	if cases[0].Input != "1 2\n" || cases[0].Score != 30 || !cases[0].IsSample {
		t.Errorf("第一个测试点 = %+v", cases[0])
	}
	if cases[1].Score != 70 || cases[1].IsSample {
		t.Errorf("第二个测试点 = %+v", cases[1])
	}
}

// zipBytesFrom re-serialises a read archive, so a test can feed an export
// straight back into the importer.
func zipBytesFrom(t *testing.T, zr *zip.Reader) []byte {
	t.Helper()
	files := map[string]string{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
	}
	return zipOf(t, files)
}

func TestExportWithoutData(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	status, zr := h.getZip("/api/teacher/problems/export.zip?data=0")
	if status != http.StatusOK {
		t.Fatalf("HTTP %d", status)
	}
	for _, n := range zipNames(zr) {
		if strings.Contains(n, "/data/") {
			t.Errorf("「不含数据」的导出里出现了 %s", n)
		}
	}
	if !strings.Contains(zipRead(t, zr, "读我.txt"), "不含测试数据") {
		t.Error("读我.txt 没有说明这是不含数据的包")
	}
}

func TestExportSingleProblem(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	h.do(http.MethodPost, "/api/teacher/problems", map[string]any{"title": "另一道"}, true)

	status, zr := h.getZip("/api/teacher/problems/1/export.zip")
	if status != http.StatusOK {
		t.Fatalf("HTTP %d", status)
	}
	for _, n := range zipNames(zr) {
		if strings.HasPrefix(n, "另一道/") {
			t.Errorf("单题导出里混进了别的题: %s", n)
		}
	}
	if zipRead(t, zr, "A+B/problem.json") == "" {
		t.Error("单题导出里没有那道题")
	}
}

// Two problems with the same title must not merge into one folder.
func TestExportDisambiguatesDuplicateTitles(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 2; i++ {
		h.do(http.MethodPost, "/api/teacher/problems", map[string]any{"title": "同名题"}, true)
	}
	status, zr := h.getZip("/api/teacher/problems/export.zip")
	if status != http.StatusOK {
		t.Fatalf("HTTP %d", status)
	}
	if zipRead(t, zr, "同名题/problem.json") == "" || zipRead(t, zr, "同名题 (2)/problem.json") == "" {
		t.Errorf("同名题目没有被分开: %v", zipNames(zr))
	}
}

// A folder a teacher assembled by hand: no problem.json, no 题面, just data.
func TestImportHandMadeFolder(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"求和/data/1.in":  "1 2\n",
		"求和/data/1.out": "3\n",
		"求和/data/2.in":  "4 5\n",
		"求和/data/2.out": "9\n",
	}))
	var out struct {
		Count    int               `json:"count"`
		Imported []importedProblem `json:"imported"`
		Warnings []string          `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 道题，警告 %v", out.Count, out.Warnings)
	}
	if out.Imported[0].Title != "求和" {
		t.Errorf("没有拿文件夹名当标题: %+v", out.Imported[0])
	}
	if out.Imported[0].Cases != 2 {
		t.Errorf("测试点数 = %d", out.Imported[0].Cases)
	}
	var p store.Problem
	status, raw = h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(status, raw, &p)
	if p.TimeLimitMS != 1000 || p.MemoryLimitMB != 256 || p.Difficulty != 2 {
		t.Errorf("缺省值不对: %+v", p)
	}
}

// Archivers wrap everything in one extra folder; that must not import as a
// single problem named after the wrapper.
func TestImportStepsIntoAWrapperFolder(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"题库导出/甲/problem.json": `{"title":"甲"}`,
		"题库导出/甲/data/1.in":    "1\n",
		"题库导出/甲/data/1.out":   "1\n",
		"题库导出/乙/problem.json": `{"title":"乙"}`,
	}))
	var out struct {
		Count    int               `json:"count"`
		Imported []importedProblem `json:"imported"`
		Warnings []string          `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 2 {
		t.Fatalf("导入 %d 道题（应为 2），%+v 警告 %v", out.Count, out.Imported, out.Warnings)
	}
}

// Importing twice leaves two copies and touches nothing that existed: ids are
// never reused, because papers and templates point at problems by id.
func TestImportAlwaysCreatesNew(t *testing.T) {
	h := newHarness(t)
	pkg := zipOf(t, map[string]string{
		"甲/problem.json": `{"title":"甲","time_limit_ms":1234}`,
	})
	for i := 0; i < 2; i++ {
		status, raw := h.postZip("/api/teacher/problems/import", pkg)
		h.mustJSON(status, raw, nil)
	}
	var list []store.Problem
	status, raw := h.do(http.MethodGet, "/api/teacher/problems", nil, true)
	h.mustJSON(status, raw, &list)
	if len(list) != 2 {
		t.Fatalf("题库里有 %d 道题，应为 2", len(list))
	}
	if list[0].ID == list[1].ID {
		t.Error("两次导入用了同一个 ID")
	}
}

// Path traversal is refused for the whole file, not cleaned up quietly.
func TestImportRejectsPathTraversal(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"../../evil.txt":  "x",
		"好题/problem.json": `{"title":"好题"}`,
	}))
	if status != http.StatusBadRequest {
		t.Fatalf("带 ../ 的包没有被拒: HTTP %d %s", status, raw)
	}
	var list []store.Problem
	s2, r2 := h.do(http.MethodGet, "/api/teacher/problems", nil, true)
	h.mustJSON(s2, r2, &list)
	if len(list) != 0 {
		t.Errorf("被拒的包却导入了 %d 道题", len(list))
	}
}

func TestImportRejectsNonZip(t *testing.T) {
	h := newHarness(t)
	if status, _ := h.postZip("/api/teacher/problems/import", []byte("这不是 zip")); status != http.StatusBadRequest {
		t.Errorf("非 zip 没有被拒: HTTP %d", status)
	}
	if status, _ := h.postZip("/api/teacher/problems/import", nil); status != http.StatusBadRequest {
		t.Errorf("空请求体没有被拒: HTTP %d", status)
	}
}

// --------------------------------------------------- bare test-data import

func TestImportLooseTestcases(t *testing.T) {
	h := newHarness(t)
	h.seedPractice() // problem 1 already has two cases

	status, raw := h.postZip("/api/teacher/problems/1/testcases/import", zipOf(t, map[string]string{
		"1.in": "1\n", "1.out": "1\n",
		"2.in": "2\n", "2.out": "4\n",
		"10.in": "10\n", "10.out": "100\n",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 3 {
		t.Fatalf("导入 %d 个测试点，警告 %v", out.Count, out.Warnings)
	}

	var cases []testcaseView
	status, raw = h.do(http.MethodGet, "/api/teacher/problems/1/testcases", nil, true)
	h.mustJSON(status, raw, &cases)
	// Natural order: 1, 2, 10 - not 1, 10, 2.
	got := []string{cases[0].Input, cases[1].Input, cases[2].Input}
	if strings.Join(got, "|") != "1\n|2\n|10\n" {
		t.Errorf("测试点顺序不对: %v", got)
	}
}

func TestImportLooseTestcasesAcceptsAnsAndFolders(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	status, raw := h.postZip("/api/teacher/problems/1/testcases/import", zipOf(t, map[string]string{
		"data/01.in": "a\n", "data/01.ans": "A\n",
		"data/02.in": "b\n", "data/02.ans": "B\n",
		"data/.DS_Store": "junk",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 2 {
		t.Fatalf("导入 %d 个测试点，警告 %v", out.Count, out.Warnings)
	}
	for _, w := range out.Warnings {
		if strings.Contains(w, "DS_Store") {
			t.Errorf("压缩软件的垃圾文件被当成了问题: %v", out.Warnings)
		}
	}
}

// A stray file is reported once, as an unrecognised file - not twice, once
// more as a test case missing its other half that was never a test case.
func TestStrayFileWarnsOnlyOnce(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	status, raw := h.postZip("/api/teacher/problems/1/testcases/import", zipOf(t, map[string]string{
		"1.in": "1\n", "1.out": "1\n",
		"readme.txt": "说明",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 个测试点", out.Count)
	}
	if len(out.Warnings) != 1 {
		t.Errorf("一个无关文件产生了 %d 条警告: %v", len(out.Warnings), out.Warnings)
	}
	if len(out.Warnings) > 0 && !strings.Contains(out.Warnings[0], "readme.txt") {
		t.Errorf("警告没有指名那个文件: %v", out.Warnings)
	}
}

func TestImportLooseTestcasesReportsUnpaired(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	status, raw := h.postZip("/api/teacher/problems/1/testcases/import", zipOf(t, map[string]string{
		"1.in": "1\n", "1.out": "1\n",
		"2.in": "2\n", // no 2.out
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Errorf("导入了 %d 个测试点，应为 1", out.Count)
	}
	if len(out.Warnings) == 0 || !strings.Contains(strings.Join(out.Warnings, " "), "2") {
		t.Errorf("没有报告落单的 2.in: %v", out.Warnings)
	}
}

func TestImportLooseTestcasesRefusesEmpty(t *testing.T) {
	h := newHarness(t)
	h.seedPractice()
	status, raw := h.postZip("/api/teacher/problems/1/testcases/import", zipOf(t, map[string]string{
		"readme.txt": "没有测试数据",
	}))
	if status != http.StatusBadRequest {
		t.Errorf("没有测试数据的包被接受了: HTTP %d %s", status, raw)
	}
	// And the problem's existing cases must be untouched.
	var cases []testcaseView
	s2, r2 := h.do(http.MethodGet, "/api/teacher/problems/1/testcases", nil, true)
	h.mustJSON(s2, r2, &cases)
	if len(cases) != 2 {
		t.Errorf("被拒的导入却动了原有测试数据: %d 个", len(cases))
	}
}

func TestImportTestcasesMissingProblem(t *testing.T) {
	h := newHarness(t)
	status, _ := h.postZip("/api/teacher/problems/99/testcases/import", zipOf(t, map[string]string{
		"1.in": "1\n", "1.out": "1\n",
	}))
	if status != http.StatusNotFound {
		t.Errorf("往不存在的题目导数据没有返回 404: HTTP %d", status)
	}
}

// cases.json carries the scores; a mismatched length is reported rather than
// silently attaching case 2's score to case 10.
func TestImportCasesJSONMismatchWarns(t *testing.T) {
	h := newHarness(t)
	meta, _ := json.Marshal([]caseMeta{{Score: 55, IsSample: true}})
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"甲/problem.json":    `{"title":"甲"}`,
		"甲/data/1.in":       "1\n",
		"甲/data/1.out":      "1\n",
		"甲/data/2.in":       "2\n",
		"甲/data/2.out":      "2\n",
		"甲/data/cases.json": string(meta),
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 道题", out.Count)
	}
	if len(out.Warnings) == 0 {
		t.Error("cases.json 条数对不上却没有警告")
	}
	var cases []testcaseView
	s2, r2 := h.do(http.MethodGet, "/api/teacher/problems/1/testcases", nil, true)
	h.mustJSON(s2, r2, &cases)
	if cases[0].Score != 55 || !cases[0].IsSample {
		t.Errorf("第一个测试点没有用 cases.json 的分值: %+v", cases[0])
	}
	if cases[1].Score != 10 {
		t.Errorf("缺的那条应该用默认 10 分: %+v", cases[1])
	}
}

func TestNaturalLess(t *testing.T) {
	in := []string{"10", "2", "1", "big2", "big10", "a"}
	want := []string{"1", "2", "10", "a", "big2", "big10"}
	got := append([]string(nil), in...)
	for i := 0; i < len(got); i++ {
		for j := i + 1; j < len(got); j++ {
			if naturalLess(got[j], got[i]) {
				got[i], got[j] = got[j], got[i]
			}
		}
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("naturalLess 排出来是 %v，想要 %v", got, want)
	}
}

func TestCleanEntryNameRejectsEscapes(t *testing.T) {
	for _, bad := range []string{
		"../x", "a/../../x", "/etc/passwd", `..\x`, `C:/x`, "a\x00b",
	} {
		if _, ok := cleanEntryName(bad); ok {
			t.Errorf("%q 应该被拒绝", bad)
		}
	}
	for _, good := range []string{"a/b.in", "题目/data/1.in", `题目\data\1.in`} {
		if _, ok := cleanEntryName(good); !ok {
			t.Errorf("%q 不该被拒绝", good)
		}
	}
}

// zipOfNonUTF8 builds an archive whose entry names are flagged as not UTF-8,
// which is what Windows' own tar produces for Chinese filenames - it says
// "Can't translate pathname to CP437" and writes mangled bytes.
func zipOfNonUTF8(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := zw.CreateHeader(&zip.FileHeader{Name: name, NonUTF8: true, Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The statement's filename is Chinese, so it is the first thing a non-UTF-8
// archive loses. Losing it silently is how a teacher ends up with a bank of
// blank problems - found on a real Windows machine, where `tar -a -cf` mangles
// 题面.md into ?????.md and the import came back with an empty statement and
// no warning at all.
func TestMangledStatementNameStillImports(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOfNonUTF8(t, map[string]string{
		"? + ?/problem.json": `{"title":"甲 + 乙"}`,
		"? + ?/?????.md":     "# 题面\n求 a+b。",
		"? + ?/data/1.in":    "1 2\n",
		"? + ?/data/1.out":   "3\n",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 道题，警告 %v", out.Count, out.Warnings)
	}

	var p store.Problem
	status, raw = h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(status, raw, &p)
	if p.Title != "甲 + 乙" {
		t.Errorf("标题应该来自 problem.json: %q", p.Title)
	}
	if p.DescriptionMD != "# 题面\n求 a+b。" {
		t.Errorf("题面丢了: %q", p.DescriptionMD)
	}
	if len(out.Warnings) != 0 {
		t.Errorf("「?」式乱码在包里查不出来，不该硬报一条警告: %v", out.Warnings)
	}
}

// The other mangling is detectable: raw GBK bytes are not valid UTF-8, so the
// zip reader flags them and the teacher gets told to repack.
func TestNonUTF8NamesAreReported(t *testing.T) {
	h := newHarness(t)
	gbk := string([]byte{0xCC, 0xE2, 0xC3, 0xE6}) + ".md" // 题面 in GBK
	status, raw := h.postZip("/api/teacher/problems/import", zipOfNonUTF8(t, map[string]string{
		"甲/problem.json": `{"title":"甲"}`,
		"甲/" + gbk:       "正文",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 道题", out.Count)
	}
	if !strings.Contains(strings.Join(out.Warnings, " "), "UTF-8") {
		t.Errorf("没有提醒文件名编码有问题: %v", out.Warnings)
	}
	// And the statement is still recovered, by extension.
	var p store.Problem
	s2, r2 := h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(s2, r2, &p)
	if p.DescriptionMD != "正文" {
		t.Errorf("题面没能靠扩展名救回来: %q", p.DescriptionMD)
	}
}

// Several .md files and no 题面.md is ambiguous: say so rather than guess.
func TestAmbiguousStatementIsReported(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"甲/problem.json": `{"title":"甲"}`,
		"甲/a.md":         "一",
		"甲/b.md":         "二",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if out.Count != 1 {
		t.Fatalf("导入 %d 道题", out.Count)
	}
	var p store.Problem
	s2, r2 := h.do(http.MethodGet, "/api/teacher/problems/1", nil, true)
	h.mustJSON(s2, r2, &p)
	if p.DescriptionMD != "" {
		t.Errorf("有歧义时不该猜一个: %q", p.DescriptionMD)
	}
	if len(out.Warnings) == 0 {
		t.Error("有多个 .md 却没有提示")
	}
}

// An ASCII-named statement must not trip the encoding warning.
func TestPlainPackageHasNoEncodingWarning(t *testing.T) {
	h := newHarness(t)
	status, raw := h.postZip("/api/teacher/problems/import", zipOf(t, map[string]string{
		"甲/problem.json": `{"title":"甲"}`,
		"甲/题面.md":        "正文",
	}))
	var out struct {
		Count    int      `json:"count"`
		Warnings []string `json:"warnings"`
	}
	h.mustJSON(status, raw, &out)
	if len(out.Warnings) != 0 {
		t.Errorf("正常的包不该有警告: %v", out.Warnings)
	}
}
