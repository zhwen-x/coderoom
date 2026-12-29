package similarity

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
)

// framework is the kind of skeleton a teacher hands out: long enough to
// dominate a short answer, which is the whole problem.
func framework() string {
	var b strings.Builder
	b.WriteString("#include <iostream>\n#include <vector>\n#include <string>\nusing namespace std;\n")
	b.WriteString("struct Node { int value; Node* next; Node(int v): value(v), next(nullptr) {} };\n")
	b.WriteString("class List {\n public:\n  List(): head(nullptr), size_(0) {}\n")
	b.WriteString("  void push(int v) { Node* n = new Node(v); n->next = head; head = n; ++size_; }\n")
	b.WriteString("  int size() const { return size_; }\n")
	b.WriteString("  void dump() const { for (Node* p = head; p; p = p->next) cout << p->value << ' '; cout << endl; }\n")
	b.WriteString(" private:\n  Node* head;\n  int size_;\n};\n")
	b.WriteString("int solve(List& list, int target);\n")
	b.WriteString("int main() {\n  int n; cin >> n;\n  List list;\n")
	b.WriteString("  for (int i = 0; i < n; ++i) { int x; cin >> x; list.push(x); }\n")
	b.WriteString("  int target; cin >> target;\n  cout << solve(list, target) << endl;\n  return 0;\n}\n")
	return b.String()
}

// Two different answers written on top of the same framework must not look
// like copies of each other. This is the failure the feature would otherwise
// cause: identifiers are normalised, so the shared skeleton puts identical
// fingerprints in every submission in the class.
func TestBaseSubtractionSeparatesDifferentAnswers(t *testing.T) {
	tpl := framework()
	a := tpl + "int solve(List& list, int target) {\n  int count = 0;\n" +
		"  for (int i = 0; i < list.size(); ++i) { if (i % target == 0) count += i * 2; }\n" +
		"  while (count > 1000) { count /= 3; count -= 7; }\n  return count;\n}\n"
	b := tpl + "int solve(List& list, int target) {\n  int acc = 1;\n" +
		"  vector<int> seen;\n  for (int j = target; j > 0; --j) { seen.push_back(j); acc = acc * 31 % 99991; }\n" +
		"  for (size_t k = 0; k < seen.size(); ++k) { if (seen[k] & 1) acc += seen[k]; }\n  return acc;\n}\n"

	before := Compare(Analyse("A", "cpp", a), Analyse("B", "cpp", b))
	base := NewBase("cpp", tpl)
	if base == nil {
		t.Fatal("模板太短，没能建出 base")
	}
	after := Compare(
		AnalyseWithBase("A", "cpp", a, base),
		AnalyseWithBase("B", "cpp", b, base))

	t.Logf("不减模板 %d%%（共享 %d），减掉模板 %d%%（共享 %d）",
		before.Score, before.Shared, after.Score, after.Shared)
	if before.Score < 50 {
		t.Fatalf("这个例子没有重现问题：不减模板才 %d%%，测试本身没意义", before.Score)
	}
	if after.Score >= before.Score {
		t.Errorf("减掉模板之后没有下降: %d%% -> %d%%", before.Score, after.Score)
	}
	const reportingCutoff = 50 // api_similarity.go 的 defaultSimilarityCutoff
	if before.Score < reportingCutoff {
		t.Fatalf("不减模板本来就不会被报出来（%d%%），这个例子证明不了什么", before.Score)
	}
	if after.Score >= reportingCutoff {
		t.Errorf("两个不同的答案减掉模板后仍有 %d%%，还是会被报成相似", after.Score)
	}
}

// Subtracting the framework must not hide an actual copy: two students who
// handed in the same answer still look the same afterwards.
func TestBaseSubtractionStillCatchesACopy(t *testing.T) {
	tpl := framework()
	answer := "int solve(List& list, int target) {\n  int count = 0;\n" +
		"  for (int i = 0; i < list.size(); ++i) { if (i % target == 0) count += i * 2; }\n" +
		"  while (count > 1000) { count /= 3; count -= 7; }\n  return count;\n}\n"
	// The second student renamed the variables, which the tokeniser already
	// normalises away - the point here is that the base subtraction does not
	// take the evidence with it. Whole identifiers only: a plain string
	// replace of "i" would also rewrite if/int/list, which is not a rename of
	// the program but a different one.
	copied := regexp.MustCompile(`\b(count|target)\b`).
		ReplaceAllStringFunc(answer, func(w string) string {
			if w == "count" {
				return "total"
			}
			return "goal"
		})

	base := NewBase("cpp", tpl)
	m := Compare(
		AnalyseWithBase("A", "cpp", tpl+answer, base),
		AnalyseWithBase("B", "cpp", tpl+copied, base))
	if m.Score < 80 {
		t.Errorf("抄袭被模板扣除掩盖了: %d%%（共享 %d）", m.Score, m.Shared)
	}
}

// The length gate has to apply to what is left after the subtraction. A
// one-line answer inside a long template is exactly the case where every
// correct answer looks like every other one.
func TestShortAnswerInsideLongTemplateIsSkipped(t *testing.T) {
	tpl := framework()
	tiny := tpl + "int solve(List& list, int target) { return list.size() + target; }\n"

	if d := Analyse("A", "cpp", tiny); d.TooShort {
		t.Fatal("不减模板时它本来是够长的，测试前提不成立")
	}
	d := AnalyseWithBase("A", "cpp", tiny, NewBase("cpp", tpl))
	if !d.TooShort {
		t.Errorf("模板之外只有一行，却没有被当成太短: tokens=%d", d.Tokens)
	}
	if len(d.Fingerprints) != 0 {
		t.Errorf("太短的文档不该留下指纹: %d 个", len(d.Fingerprints))
	}
}

// Tokens is what the teacher reads next to the score, so after a subtraction
// it has to describe the student's own code, not the framework.
func TestTokensReportOwnWorkAfterSubtraction(t *testing.T) {
	tpl := framework()
	src := tpl + "int solve(List& list, int target) {\n  int count = 0;\n" +
		"  for (int i = 0; i < list.size(); ++i) { if (i % target == 0) count += i * 2; }\n" +
		"  while (count > 1000) { count /= 3; count -= 7; }\n  return count;\n}\n"
	whole := Analyse("A", "cpp", src)
	own := AnalyseWithBase("A", "cpp", src, NewBase("cpp", tpl))
	if own.Tokens >= whole.Tokens {
		t.Errorf("扣除后的 token 数没有变小: %d -> %d", whole.Tokens, own.Tokens)
	}
	if own.Tokens == 0 {
		t.Error("扣除后 token 数归零了，那会让教师以为什么都没写")
	}
}

// No template, or one too short to fingerprint: behave exactly as before.
func TestNoBaseBehavesAsBefore(t *testing.T) {
	src := framework() + "int solve(List& l, int t) { return t; }\n"
	a := Analyse("A", "cpp", src)
	b := AnalyseWithBase("A", "cpp", src, nil)
	if a.Tokens != b.Tokens || a.TooShort != b.TooShort ||
		fmt.Sprint(a.Fingerprints) != fmt.Sprint(b.Fingerprints) {
		t.Errorf("没有模板时结果变了:\n%+v\n%+v", a, b)
	}
	if NewBase("cpp", "int x;") != nil {
		t.Error("太短的模板应该当成没有模板")
	}
	if NewBase("cpp", "") != nil {
		t.Error("空模板应该当成没有模板")
	}
}
