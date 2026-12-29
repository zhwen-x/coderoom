package server

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	"coderoom/internal/protocol"
	"coderoom/internal/store"
)

// Import and export for the problem bank.
//
// The point of it is moving a bank between machines: a teacher builds problems
// on their office PC and the exam runs on the lab's teacher machine. Until
// this existed the only way was to retype every problem, test data included -
// and test data is exactly the part nobody can retype.
//
// The package is a zip of one folder per problem, each folder self-contained:
//
//	A+B/
//	  problem.json     标题、时限、内存、难度、标签、样例 ...
//	  题面.md           description_md
//	  data/1.in 1.out  测试数据，按测试点编号
//	  data/cases.json  每个测试点的分值与是否样例
//
// Deliberately no top-level manifest listing every problem. A manifest plus
// per-folder metadata is two sources of truth, and when they disagree nobody
// can say which one is right. The importer walks the folders instead, which
// also means a teacher can assemble one by hand in Explorer.

const (
	// importMaxZipBytes caps the upload itself.
	importMaxZipBytes = 256 << 20
	// importMaxUncompressedBytes caps what the upload is allowed to expand
	// into. archive/zip will happily turn ten kilobytes into ten gigabytes,
	// and the uncompressed size in the header is a claim by whoever built the
	// file, not a fact - so this is counted while reading, not read off.
	importMaxUncompressedBytes = 1 << 30
	// importMaxCaseBytes is the cap on one test-case file.
	importMaxCaseBytes = 64 << 20
)

// problemMeta is problem.json. It is the Problem model minus everything
// derived, minus the id, and minus description_md - which lives in 题面.md so
// that the part a teacher actually edits is a readable file and not a string
// with \n in it.
type problemMeta struct {
	Title         string            `json:"title"`
	InputDesc     string            `json:"input_desc"`
	OutputDesc    string            `json:"output_desc"`
	Samples       []protocol.Sample `json:"samples"`
	TimeLimitMS   int               `json:"time_limit_ms"`
	MemoryLimitMB int               `json:"memory_limit_mb"`
	Difficulty    int               `json:"difficulty"`
	Tags          []string          `json:"tags"`
	ScoreMode     string            `json:"score_mode"`
	FloatEps      float64           `json:"float_eps"`
}

// caseMeta is one line of data/cases.json, positional with the numbered files.
type caseMeta struct {
	Score    int  `json:"score"`
	IsSample bool `json:"is_sample"`
}

const packageReadme = `CodeRoom 题库包
================

每个文件夹是一道题，文件夹本身是完整的——没有总清单文件，所以不会出现
「清单和文件夹对不上、而没人知道该信哪个」的情况。

  <题目标题>/
    problem.json    标题、时限、内存、难度、标签、样例、计分方式、浮点容差
    题面.md          题面正文（Markdown）
    template.cpp    发给学生的代码框架（有就带上，按语言一个文件）
    template.py     同上，Python 的那份
    data/1.in       第 1 个测试点的输入
    data/1.out      第 1 个测试点的期望输出
    data/cases.json 每个测试点的分值与是否样例，顺序与编号对应

手工拼一个包也可以，缺的部分都有默认值：
  · 没有 problem.json  → 用文件夹名当标题，其余取默认（1 秒 / 256MB / 难度 2）
  · 没有 题面.md        → 题面为空，导入后再在题库里补
  · 没有 template.*    → 这道题不发代码框架，学生从空白开始写
  · 没有 data/cases.json → 每个测试点 10 分、都不是样例
  · 没有 data/          → 导入成一道没有测试数据的题目，题库里会标 "0 ⚠"

导入时题目一律新建，不会覆盖或改动题库里已有的题目——因为试卷和组卷模板都按
题目 ID 指向题目，沿用包里的 ID 会悄悄改写已有试卷指向的题目。所以同一个包导
两次会出现两套，需要的话自己删掉一套。

只想导入某道题的测试数据（手上只有 1.in/1.out 这种压缩包）：到题库里那道题的
「测试数据」对话框，用「从压缩包导入」。

解压出来改完想再压回去的话，别用 Windows 自带的 tar 命令——它会把中文文件名
压成一串问号（压的时候自己会提示 "Can't translate pathname to CP437"）。
用 7-Zip 或资源管理器右键的「压缩」。真压坏了也不要紧：题目信息取自
problem.json，题面靠扩展名也能认出来，不会丢。
`

// ------------------------------------------------------------------ export

// handleExportProblems writes the whole bank as a package.
func (s *Server) handleExportProblems(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListProblems(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writePackage(w, r, list, "problems.zip")
}

// handleExportProblem writes one problem, in the same shape, so that a single
// problem and a whole bank go back in through the same importer.
func (s *Server) handleExportProblem(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	p, err := s.st.GetProblem(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "题目不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	s.writePackage(w, r, []*store.Problem{p}, fmt.Sprintf("problem-%d.zip", id))
}

// writePackage streams the zip straight to the client.
//
// Streamed rather than built in memory because a bank's test data is the big
// part - a few hundred megabytes is ordinary - and the headers go out before
// the first problem is read, so a failure half way through cannot be turned
// into an error response. That is the trade the code.zip export already makes;
// the alternative is buffering a whole bank to be able to apologise about it.
func (s *Server) writePackage(w http.ResponseWriter, r *http.Request,
	list []*store.Problem, filename string) {

	withData := r.URL.Query().Get("data") != "0"

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename=%q`, filename))

	zw := zip.NewWriter(w)
	defer zw.Close()

	if f, err := zw.Create("读我.txt"); err == nil {
		// BOM for the same reason as the CSV exports: Notepad reads a BOM-less
		// UTF-8 file as the local ANSI codepage and mangles every character.
		_, _ = f.Write([]byte{0xEF, 0xBB, 0xBF})
		_, _ = io.WriteString(f, packageReadme)
		if !withData {
			_, _ = io.WriteString(f,
				"\n注意：这个包是「不含测试数据」导出的，每道题都没有 data/ 目录。\n"+
					"导入后需要自己补测试数据，否则那些题目无法判题。\n")
		}
	}

	used := map[string]bool{}
	for _, p := range list {
		dir := uniqueDir(used, zipSafe(p.Title))
		if err := s.writeProblem(r, zw, dir, p, withData); err != nil {
			// Nothing useful can be said to the client at this point: the zip
			// headers are already out. Log it and stop writing, so the
			// teacher gets a truncated archive their zip tool will complain
			// about rather than a complete-looking one that is missing a
			// problem.
			s.logger.Printf("导出题库失败（已写出部分内容）: %v", err)
			return
		}
	}
}

// uniqueDir keeps two problems with the same title from writing into the same
// folder, which would otherwise silently merge them.
func uniqueDir(used map[string]bool, base string) string {
	name := base
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%s (%d)", base, i)
	}
	used[name] = true
	return name
}

func (s *Server) writeProblem(r *http.Request, zw *zip.Writer, dir string,
	p *store.Problem, withData bool) error {

	meta := problemMeta{
		Title: p.Title, InputDesc: p.InputDesc, OutputDesc: p.OutputDesc,
		Samples: p.Samples, TimeLimitMS: p.TimeLimitMS,
		MemoryLimitMB: p.MemoryLimitMB, Difficulty: p.Difficulty,
		Tags: p.Tags, ScoreMode: p.ScoreMode, FloatEps: p.FloatEps,
	}
	if meta.Samples == nil {
		meta.Samples = []protocol.Sample{}
	}
	if meta.Tags == nil {
		meta.Tags = []string{}
	}
	blob, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := writeZipFile(zw, dir+"/problem.json", blob); err != nil {
		return err
	}
	if err := writeZipFile(zw, dir+"/题面.md", []byte(p.DescriptionMD)); err != nil {
		return err
	}
	// The handed-out 代码框架, one file per language, named by the extension a
	// teacher would expect. Carried even by a 「不含数据」 export: a framework
	// is part of the question, not part of the answer.
	//
	// Fetched here rather than read off p: ListProblems deliberately leaves
	// Templates nil (the bank table does not show them and a bank of long
	// skeletons is a lot of bytes for nothing), so the whole-bank export would
	// otherwise ship a package with every framework silently missing.
	tpls, err := s.st.Templates(r.Context(), p.ID)
	if err != nil {
		return err
	}
	for _, lang := range protocol.AllLanguages() {
		code := tpls[lang]
		if code == "" {
			continue
		}
		if err := writeZipFile(zw,
			fmt.Sprintf("%s/template%s", dir, templateExt(lang)), []byte(code)); err != nil {
			return err
		}
	}
	if !withData {
		return nil
	}

	cases, err := s.st.ListTestcases(r.Context(), p.ID)
	if err != nil {
		return err
	}
	if len(cases) == 0 {
		return nil
	}
	metas := make([]caseMeta, 0, len(cases))
	for i, c := range cases {
		n := i + 1
		if err := copyZipFile(zw, fmt.Sprintf("%s/data/%d.in", dir, n), c.InputPath); err != nil {
			return err
		}
		if err := copyZipFile(zw, fmt.Sprintf("%s/data/%d.out", dir, n), c.OutputPath); err != nil {
			return err
		}
		metas = append(metas, caseMeta{Score: c.Score, IsSample: c.IsSample})
	}
	blob, err = json.MarshalIndent(metas, "", "  ")
	if err != nil {
		return err
	}
	return writeZipFile(zw, dir+"/data/cases.json", blob)
}

// templateExt maps a language to the file extension its template is written
// with, so a teacher opening the package sees template.cpp rather than
// template.cpp-the-language-tag.
func templateExt(lang string) string {
	switch lang {
	case "cpp":
		return ".cpp"
	case "c":
		return ".c"
	case "python":
		return ".py"
	}
	return "." + lang
}

// langFromTemplateName is the reverse, for import. Returns "" for a file that
// is not a template.
func langFromTemplateName(base string) string {
	lower := strings.ToLower(base)
	if !strings.HasPrefix(lower, "template.") {
		return ""
	}
	switch strings.TrimPrefix(lower, "template") {
	case ".cpp", ".cc", ".cxx":
		return "cpp"
	case ".c":
		return "c"
	case ".py":
		return "python"
	}
	return ""
}

func writeZipFile(zw *zip.Writer, name string, body []byte) error {
	f, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = f.Write(body)
	return err
}

// copyZipFile streams one test-data file in rather than reading it whole: a
// single case can be tens of megabytes.
func copyZipFile(zw *zip.Writer, name, src string) error {
	in, err := os.Open(src)
	if err != nil {
		// A case file that has gone missing must not abort the export of
		// everything else - the teacher is usually exporting precisely
		// because something is wrong with this machine.
		if os.IsNotExist(err) {
			f, cerr := zw.Create(name)
			if cerr == nil {
				_, _ = io.WriteString(f, "")
			}
			return nil
		}
		return err
	}
	defer in.Close()
	f, err := zw.Create(name)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, in)
	return err
}

// ------------------------------------------------------------------ import

// importedProblem is one line of the report the teacher sees afterwards.
type importedProblem struct {
	Folder string `json:"folder"`
	Title  string `json:"title"`
	ID     int64  `json:"id"`
	Cases  int    `json:"cases"`
}

// handleImportProblems reads a package and adds every problem in it.
//
// The zip arrives as the raw request body rather than as multipart: nothing
// else in this product uploads a file, and a raw body needs no multipart
// parser and no base64 padding - the browser can hand fetch() the File object
// directly.
//
// Every problem is created new. Never matched against, never overwritten: a
// paper (paper_items.problem_id) and a template (fixed_problem_id, pool) both
// point at problems by id, so reusing an id from the package would silently
// repoint an existing exam at a different question. The cost is that
// importing the same package twice leaves two copies, which a teacher can see
// and delete; the alternative is damage they cannot see.
func (s *Server) handleImportProblems(w http.ResponseWriter, r *http.Request) {
	zr, cleanup, err := readZipBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_zip", err.Error())
		return
	}
	defer cleanup()

	folders, err := groupByFolder(zr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_zip", err.Error())
		return
	}
	if len(folders) == 0 {
		writeError(w, http.StatusBadRequest, "empty_package",
			"压缩包里没有找到题目文件夹。每道题应该是一个文件夹，"+
				"里面放 problem.json / 题面.md / data/。")
		return
	}

	var (
		imported []importedProblem
		warnings []string
		budget   = int64(importMaxUncompressedBytes)
	)
	for _, name := range sortedKeys(folders) {
		p, cases, warns, err := readProblemFolder(folders[name], name, &budget)
		warnings = append(warnings, warns...)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s：%v，已跳过", name, err))
			continue
		}
		id, err := s.st.CreateProblem(r.Context(), p)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s：写入失败 %v，已跳过", name, err))
			continue
		}
		if len(p.Templates) > 0 {
			if err := s.st.SetTemplates(r.Context(), id, p.Templates); err != nil {
				warnings = append(warnings,
					fmt.Sprintf("%s：题目已导入，但代码框架写入失败 %v", name, err))
			}
		}
		if len(cases) > 0 {
			if err := s.st.ReplaceTestcases(r.Context(), id, cases); err != nil {
				warnings = append(warnings,
					fmt.Sprintf("%s：题目已导入，但测试数据写入失败 %v", name, err))
			}
		}
		imported = append(imported, importedProblem{
			Folder: name, Title: p.Title, ID: id, Cases: len(cases),
		})
	}

	s.audit(r, "problems.import", "", map[string]any{
		"imported": len(imported), "warnings": len(warnings),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"imported": imported,
		"count":    len(imported),
		"warnings": warnings,
	})
}

// handleImportTestcases replaces one problem's test data from a bare zip of
// numbered files - the case where a teacher was handed test data and nothing
// else. Accepts 1.in/1.out, 01.in/01.ans, data/3.in, and so on.
func (s *Server) handleImportTestcases(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_id", "题目 ID 无效")
		return
	}
	if _, err := s.st.GetProblem(r.Context(), id); errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "题目不存在")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "db_error", err.Error())
		return
	}
	zr, cleanup, err := readZipBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_zip", err.Error())
		return
	}
	defer cleanup()

	budget := int64(importMaxUncompressedBytes)
	cases, warnings, err := readLooseCases(zr.File, &budget)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_zip", err.Error())
		return
	}
	if len(cases) == 0 {
		writeError(w, http.StatusBadRequest, "no_cases",
			"压缩包里没有找到成对的测试数据。文件名应该像 1.in / 1.out"+
				"（.out 也可以是 .ans），同名的 .in 和 .out 配成一个测试点。")
		return
	}
	if err := s.st.ReplaceTestcases(r.Context(), id, cases); err != nil {
		writeError(w, http.StatusInternalServerError, "io_error", err.Error())
		return
	}
	s.audit(r, "problem.testcases.import", fmt.Sprint(id),
		map[string]any{"count": len(cases)})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "count": len(cases), "warnings": warnings,
	})
}

// readZipBody buffers the upload to a temp file and opens it as a zip.
//
// To a file and not to memory: a bank with real test data is far too big to
// hold twice over in a server that is also judging code. The cleanup removes
// it whatever happens.
func readZipBody(r *http.Request) (*zip.Reader, func(), error) {
	tmp, err := os.CreateTemp("", "coderoom-import-*.zip")
	if err != nil {
		return nil, func() {}, err
	}
	cleanup := func() {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	n, err := io.Copy(tmp, http.MaxBytesReader(nil, r.Body, importMaxZipBytes+1))
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("读取上传内容失败（上限 %d MB）: %w",
			importMaxZipBytes>>20, err)
	}
	if n > importMaxZipBytes {
		cleanup()
		return nil, func() {}, fmt.Errorf("压缩包超过 %d MB 的上限", importMaxZipBytes>>20)
	}
	if n == 0 {
		cleanup()
		return nil, func() {}, errors.New("没有收到文件")
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		cleanup()
		return nil, func() {}, fmt.Errorf("这不是一个有效的 zip 压缩包: %w", err)
	}
	return zr, cleanup, nil
}

// ------------------------------------------------------- reading a package

// cleanEntryName rejects anything that tries to escape, and normalises
// separators.
//
// Zip entry names are attacker-controlled text, and "../../../windows/..." is
// the oldest trick there is. Nothing here writes a zip entry to a path built
// from its name - test data goes through ReplaceTestcases, which names its own
// files - but the names are still used to group folders and to pick titles, so
// they are cleaned at the door rather than trusted downstream.
func cleanEntryName(name string) (string, bool) {
	n := strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(n, "/") || strings.Contains(n, "\x00") {
		return "", false
	}
	// Windows drive letters ("C:/x") and UNC paths.
	if len(n) >= 2 && n[1] == ':' {
		return "", false
	}
	for _, part := range strings.Split(n, "/") {
		if part == ".." {
			return "", false
		}
	}
	n = path.Clean(n)
	if n == "." || n == "/" {
		return "", false
	}
	return n, true
}

// groupByFolder buckets entries by their top-level folder.
//
// A zip made by Explorer or by 7-Zip often wraps everything in one extra
// folder, so a package whose problems are all under "题库/" would otherwise
// import as a single problem called 题库. When exactly one top-level folder
// exists and it contains no problem of its own, it is treated as that wrapper
// and stepped into.
func groupByFolder(zr *zip.Reader) (map[string][]*zip.File, error) {
	out := map[string][]*zip.File{}
	for _, f := range zr.File {
		name, ok := cleanEntryName(f.Name)
		if !ok {
			return nil, fmt.Errorf("压缩包里有不安全的路径 %q，已拒绝整个文件", f.Name)
		}
		if strings.HasSuffix(f.Name, "/") {
			continue // directory entry
		}
		if isJunkEntry(name) {
			continue
		}
		dir, rest := splitTop(name)
		if rest == "" {
			continue // a loose file at the root belongs to no problem
		}
		out[dir] = append(out[dir], f)
	}

	if len(out) == 1 {
		for dir, files := range out {
			if !folderLooksLikeProblem(dir, files) {
				inner := map[string][]*zip.File{}
				for _, f := range files {
					name, _ := cleanEntryName(f.Name)
					_, rest := splitTop(name)
					d2, rest2 := splitTop(rest)
					if rest2 == "" {
						continue
					}
					inner[d2] = append(inner[d2], f)
				}
				if len(inner) > 0 {
					return inner, nil
				}
			}
		}
	}
	return out, nil
}

// folderLooksLikeProblem decides whether a folder is a problem or a wrapper.
func folderLooksLikeProblem(dir string, files []*zip.File) bool {
	for _, f := range files {
		name, _ := cleanEntryName(f.Name)
		rest := strings.TrimPrefix(name, dir+"/")
		switch {
		case rest == "problem.json", rest == "题面.md":
			return true
		case strings.HasPrefix(rest, "data/"):
			return true
		}
	}
	return false
}

// isJunkEntry skips what archivers add on their own.
func isJunkEntry(name string) bool {
	base := path.Base(name)
	return strings.HasPrefix(name, "__MACOSX/") ||
		base == ".DS_Store" || base == "Thumbs.db" ||
		strings.HasPrefix(base, "._")
}

func splitTop(name string) (dir, rest string) {
	if i := strings.Index(name, "/"); i >= 0 {
		return name[:i], name[i+1:]
	}
	return name, ""
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// readProblemFolder turns one folder into a problem plus its test data.
//
// Everything is optional and has a default, so that a folder a teacher built
// by hand still imports: no problem.json means the folder name is the title,
// no 题面.md means an empty statement, no data/ means a problem with no test
// data - which the bank already shows as "0 ⚠".
func readProblemFolder(files []*zip.File, folder string, budget *int64) (
	*store.Problem, []store.TestcaseInput, []string, error) {

	var warnings []string
	meta := problemMeta{Title: folder}
	var desc string
	var descFound bool
	var dataFiles []*zip.File
	var otherMD []*zip.File
	var templates map[string]string
	mangled := false

	for _, f := range files {
		name, _ := cleanEntryName(f.Name)
		rest := strings.TrimPrefix(name, folder+"/")
		// Names that are not valid UTF-8 at all - raw GBK bytes, which is what
		// WinRAR on a Chinese Windows writes without the UTF-8 flag. Those are
		// detectable. The other mangling is not: Windows' own tar replaces
		// every Chinese character with "?" and the result is valid ASCII, so
		// nothing in the archive records that anything was lost. That case is
		// handled by recovering rather than by warning - see the .md fallback
		// below.
		if f.NonUTF8 {
			mangled = true
		}
		switch {
		case rest == "problem.json":
			blob, err := readEntry(f, budget)
			if err != nil {
				return nil, nil, warnings, err
			}
			if err := json.Unmarshal(blob, &meta); err != nil {
				return nil, nil, warnings, fmt.Errorf("problem.json 解析失败: %w", err)
			}
		case rest == "题面.md", rest == "statement.md":
			blob, err := readEntry(f, budget)
			if err != nil {
				return nil, nil, warnings, err
			}
			desc = string(blob)
			descFound = true
		case strings.HasPrefix(rest, "data/"):
			dataFiles = append(dataFiles, f)
		case langFromTemplateName(rest) != "":
			blob, err := readEntry(f, budget)
			if err != nil {
				return nil, nil, warnings, err
			}
			if templates == nil {
				templates = map[string]string{}
			}
			templates[langFromTemplateName(rest)] = string(blob)
		case strings.HasSuffix(strings.ToLower(rest), ".md"):
			otherMD = append(otherMD, f)
		}
	}

	// The statement's own filename is Chinese, so it is the first thing a
	// non-UTF-8 archive loses - and losing it silently is how a teacher ends
	// up with a bank of blank problems. One unambiguous .md in the folder is
	// taken as the statement whatever it is called.
	if !descFound && len(otherMD) == 1 {
		blob, err := readEntry(otherMD[0], budget)
		if err != nil {
			return nil, nil, warnings, err
		}
		desc = string(blob)
		descFound = true
	} else if !descFound && len(otherMD) > 1 {
		warnings = append(warnings, fmt.Sprintf(
			"%s：有多个 .md 文件而没有 题面.md，题面没有导入", folder))
	}
	if mangled {
		warnings = append(warnings, fmt.Sprintf(
			"%s：压缩包里的文件名不是 UTF-8 编码（旧版 WinRAR 在中文 Windows 上就这样），"+
				"中文文件名是乱码。题目信息取自 problem.json 不受影响，"+
				"但建议用 7-Zip 之类按 UTF-8 重新打包", folder))
	}

	if strings.TrimSpace(meta.Title) == "" {
		meta.Title = folder
	}

	p := &store.Problem{
		Title:         strings.TrimSpace(meta.Title),
		DescriptionMD: desc,
		InputDesc:     meta.InputDesc,
		OutputDesc:    meta.OutputDesc,
		Samples:       meta.Samples,
		TimeLimitMS:   meta.TimeLimitMS,
		MemoryLimitMB: meta.MemoryLimitMB,
		Difficulty:    meta.Difficulty,
		Tags:          meta.Tags,
		ScoreMode:     meta.ScoreMode,
		FloatEps:      meta.FloatEps,
		Templates:     templates,
	}

	cases, warns, err := readLooseCases(dataFiles, budget)
	warnings = append(warnings, prefixAll(folder, warns)...)
	if err != nil {
		return nil, nil, warnings, err
	}
	if scores := findCaseMeta(dataFiles, budget); scores != nil {
		for i := range cases {
			if i < len(scores) {
				cases[i].Score = scores[i].Score
				cases[i].IsSample = scores[i].IsSample
			}
		}
		if len(scores) != len(cases) {
			warnings = append(warnings, fmt.Sprintf(
				"%s：cases.json 有 %d 条，测试点有 %d 个，多出来的一边被忽略",
				folder, len(scores), len(cases)))
		}
	}
	return p, cases, warnings, nil
}

func prefixAll(prefix string, in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, prefix+"："+s)
	}
	return out
}

func findCaseMeta(files []*zip.File, budget *int64) []caseMeta {
	for _, f := range files {
		name, _ := cleanEntryName(f.Name)
		if path.Base(name) != "cases.json" {
			continue
		}
		blob, err := readEntry(f, budget)
		if err != nil {
			return nil
		}
		var out []caseMeta
		if json.Unmarshal(blob, &out) == nil {
			return out
		}
	}
	return nil
}

// readLooseCases pairs numbered input and output files.
//
// Pairing is by basename rather than by position, because that is the one rule
// every source of test data agrees on: 1.in goes with 1.out, 03.in with
// 03.ans, big2.in with big2.out. Ordering is natural, so 10 comes after 2 and
// not between 1 and 2 - a teacher who numbered their cases would otherwise find
// them silently reordered, and the score of case 2 attached to case 10.
func readLooseCases(files []*zip.File, budget *int64) ([]store.TestcaseInput, []string, error) {
	type pair struct{ in, out *zip.File }
	pairs := map[string]*pair{}
	var warnings []string

	for _, f := range files {
		name, ok := cleanEntryName(f.Name)
		if !ok {
			return nil, warnings, fmt.Errorf("压缩包里有不安全的路径 %q", f.Name)
		}
		if strings.HasSuffix(f.Name, "/") || isJunkEntry(name) {
			continue
		}
		base := path.Base(name)
		ext := strings.ToLower(path.Ext(base))
		key := strings.TrimSuffix(base, path.Ext(base))
		if key == "cases" {
			continue
		}
		switch ext {
		case ".in", ".input":
			if pairs[key] == nil {
				pairs[key] = &pair{}
			}
			pairs[key].in = f
		case ".out", ".ans", ".output", ".expected":
			if pairs[key] == nil {
				pairs[key] = &pair{}
			}
			pairs[key].out = f
		default:
			if ext != ".json" {
				warnings = append(warnings, fmt.Sprintf("忽略了无法识别的文件 %s", base))
			}
		}
	}

	keys := make([]string, 0, len(pairs))
	for k, p := range pairs {
		if p.in == nil || p.out == nil {
			which := "输出"
			if p.in == nil {
				which = "输入"
			}
			warnings = append(warnings,
				fmt.Sprintf("测试点 %s 缺少%s文件，已跳过", k, which))
			continue
		}
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return naturalLess(keys[i], keys[j]) })

	out := make([]store.TestcaseInput, 0, len(keys))
	for _, k := range keys {
		in, err := readEntry(pairs[k].in, budget)
		if err != nil {
			return nil, warnings, err
		}
		exp, err := readEntry(pairs[k].out, budget)
		if err != nil {
			return nil, warnings, err
		}
		out = append(out, store.TestcaseInput{
			Input: string(in), Output: string(exp), Score: 10,
		})
	}
	return out, warnings, nil
}

// readEntry decompresses one entry, charging it against the package's budget.
//
// The budget is what stops a zip bomb: the uncompressed size in a zip header
// is a claim made by whoever built the file, so the only honest way to know is
// to count the bytes as they come out and stop when there are too many.
func readEntry(f *zip.File, budget *int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	limit := importMaxCaseBytes
	if *budget < int64(limit) {
		limit = int(*budget)
	}
	blob, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(blob) > limit {
		return nil, fmt.Errorf("%s 解压后超出上限（单个文件 %d MB，整包 %d MB）",
			path.Base(f.Name), importMaxCaseBytes>>20, importMaxUncompressedBytes>>20)
	}
	*budget -= int64(len(blob))
	return blob, nil
}

// naturalLess orders "2" before "10", which plain string order does not.
func naturalLess(a, b string) bool {
	for len(a) > 0 && len(b) > 0 {
		ad, bd := isDigit(a[0]), isDigit(b[0])
		if ad && bd {
			ai, an := spanDigits(a)
			bi, bn := spanDigits(b)
			if ai != bi {
				return ai < bi
			}
			a, b = a[an:], b[bn:]
			continue
		}
		if a[0] != b[0] {
			return a[0] < b[0]
		}
		a, b = a[1:], b[1:]
	}
	return len(a) < len(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func spanDigits(s string) (int, int) {
	i := 0
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	v, _ := strconv.Atoi(s[:i])
	return v, i
}

// ------------------------------------------------- single document import

// maxDocBytes caps one statement document. A problem statement is prose; a
// megabyte of it is already a hundred times anything real.
const maxDocBytes = 4 << 20

// handleParseProblemDoc turns one Markdown or text file into a problem draft
// and returns it without saving anything.
//
// Returning a draft rather than creating a problem is the whole shape of this
// feature. The headings in a statement are conventional but not standard, so
// any parse is a guess - and a guess the teacher sees in the editor before
// pressing 保存 costs a glance, while a guess written straight into the bank
// costs a wrong problem nobody notices until an exam.
//
// The text arrives already decoded: the browser does it, because a .txt
// written on a Chinese Windows is usually GB18030 and the browser ships the
// tables for that while this server would need a new dependency to.
func (s *Server) handleParseProblemDoc(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Filename string `json:"filename"`
		Text     string `json:"text"`
		Encoding string `json:"encoding"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "请求格式错误")
		return
	}
	if len(body.Text) > maxDocBytes {
		writeError(w, http.StatusBadRequest, "too_large",
			fmt.Sprintf("文件超过 %d MB，题面不该有这么大", maxDocBytes>>20))
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeError(w, http.StatusBadRequest, "empty_doc", "文件是空的")
		return
	}

	out := parseProblemDoc(body.Text, body.Filename)
	if body.Encoding != "" && body.Encoding != "utf-8" {
		out.Notes = append(out.Notes, fmt.Sprintf(
			"这个文件不是 UTF-8，已按 %s 读取。如果中文有乱码，"+
				"请用记事本另存为 UTF-8 再导入", body.Encoding))
	}
	// Nothing is written, so there is nothing to audit yet - the audit entry
	// comes from the 保存 that follows, like any hand-made problem.
	writeJSON(w, http.StatusOK, out)
}
