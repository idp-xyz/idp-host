package doctasks

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// AnswerMark begins the line that is graded.
const AnswerMark = "答案："

// Grade is what an answer is worth: Score is the share of the fields that are right, AllRight all of them. Read is false when there is no answer line that
// can be read; Line is the line as it was written.
type Grade struct {
	Read     bool
	AllRight bool
	Score    float64
	Line     string
	Wrong    []string // the names of the fields that are not right
}

// The full-width forms a model writes in place of the marks of JSON.
var plain = strings.NewReplacer("：", ":", "，", ",", "、", ",", "｛", "{", "｝", "}", "［", "[", "］", "]", "（", "(", "）", ")", "\u3000", " ", "\u00a0", " ",
	"０", "0", "１", "1", "２", "2", "３", "3", "４", "4", "５", "5", "６", "6", "７", "7", "８", "8", "９", "9", "－", "-", "．", ".",
	"\u2010", "-", "\u2011", "-", "\u2012", "-", "\u2013", "-", "\u2014", "-", "\u2212", "-")

var quotes = strings.NewReplacer("“", `"`, "”", `"`)

var markRE = regexp.MustCompile(`答案[\s*_\x60]*[:：]`)

// Grade grades a final answer: the JSON object after its last "答案：". Full-width marks, a code fence, thousands separators, units after a number and the
// order of a list make no difference, nor does the title of a document in place of the name or number it is about (only); a list with one name too many or
// too few is wrong.
func (t *Task) Grade(answer string) Grade {
	g := Grade{}
	marks := markRE.FindAllStringIndex(answer, -1)
	var got map[string]any
	if len(marks) > 0 {
		last := marks[len(marks)-1]
		rest := answer[last[1]:]
		g.Line = strings.TrimSpace(answer[last[0]:])
		text := withoutThousands(plain.Replace(rest))
		if i := strings.Index(text, "{"); i >= 0 {
			// what follows the object (a fence) is not looked at; “ ” are JSON's marks only where the line cannot be read with them as part of a text
			for _, line := range []string{text[i:], quotes.Replace(text[i:])} {
				got = nil
				if g.Read = json.NewDecoder(strings.NewReader(line)).Decode(&got) == nil; g.Read {
					break
				}
			}
		}
	}
	right := 0
	for _, f := range t.Answer {
		if v, ok := got[f.Name]; ok && f.right(v) {
			right++
		} else {
			g.Wrong = append(g.Wrong, f.Name)
		}
	}
	g.AllRight, g.Score = right == len(t.Answer), float64(right)/float64(len(t.Answer))
	return g
}

// withoutThousands drops the commas inside numbers: 128,400 is 128400, and [1,2] stays.
func withoutThousands(s string) string {
	digit := func(i int) bool { return i >= 0 && i < len(s) && s[i] >= '0' && s[i] <= '9' }
	var b strings.Builder
	for i := range len(s) {
		if s[i] == ',' && digit(i-1) && digit(i+1) && digit(i+2) && digit(i+3) && !digit(i+4) {
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// RightAnswer is the answer line of the task as it should be.
func (t *Task) RightAnswer() string {
	var b strings.Builder
	for i, f := range t.Answer {
		if i > 0 {
			b.WriteString(",")
		}
		want, _ := json.Marshal(f.Want)
		fmt.Fprintf(&b, "%q:%s", f.Name, want)
	}
	return AnswerMark + "{" + b.String() + "}"
}

func (f Field) right(got any) bool {
	switch want := f.Want.(type) {
	case int:
		n, ok := number(got)
		return ok && n == float64(want)
	case string:
		s, ok := got.(string)
		n, one := only(s, candidates([]string{want}))
		return ok && one && n == want
	case []string:
		var items, names []string
		switch v := got.(type) {
		case string: // one name, or several in one text
			items = strings.Split(plain.Replace(v), ",")
		case []any:
			for _, x := range v {
				s, ok := x.(string)
				if !ok {
					return false
				}
				items = append(items, s)
			}
		default:
			return false
		}
		for _, item := range items {
			if strings.TrimSpace(item) == "" {
				continue
			}
			n, one := only(item, candidates(want))
			if !one {
				return false
			}
			names = append(names, n)
		}
		return slices.Equal(set(names), set(want))
	}
	return false
}

var numberRE = regexp.MustCompile(`^\s*(-?\d+(?:\.\d+)?)\s*\D*$`)

// number reads a number, also one written as a text with its unit after it.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x)
	case string:
		if m := numberRE.FindStringSubmatch(x); m != nil {
			n, err := strconv.ParseFloat(m[1], 64)
			return n, err == nil
		}
	}
	return 0, false
}

// kinds are the names an answer may be asked for, by kind: a second one of the same kind in an item makes it no answer.
var kinds = [][]string{supplierNames, warehouses, projects, slices.Concat(approvers, owners, clerks)}

// candidates are the names of the kind the wanted ones are of. Numbers have none: a number is known by its form.
func candidates(want []string) []string {
	for _, names := range kinds {
		if len(want) > 0 && slices.Contains(names, want[0]) {
			return names
		}
	}
	return want
}

var (
	// A document's number (FP-2026-5544) with what is strung on to it: FP-2026-5544/5786 is two numbers, and equal to neither.
	docNumberRE = regexp.MustCompile(`[A-Z]+-\d{4}-\d+(?:[\s/~,和与及-]+\d+)*`)
	docIDRE     = regexp.MustCompile(`(?i)doc-\d+`)
	// A name that stands by itself (NUL is its place), with the legal form of a company or the rest of the title of a document about it.
	aloneRE = regexp.MustCompile(`(?:^|[^\pL\pN])\x00(?:有限公司)?(?:(?:供货与服务)?(?:框架)?合同|(?:2026年)?(?:第三季度)?巡检报告|(?:2026年)?(?:9月)?月报)?(?:$|[^\pL\pN])`)
)

// only returns the one name an item of an answer gives, and false when it gives none, more than one, or one that is a part of something else. Where the
// names are the numbers of documents, it returns the one number in the item, whichever it is.
func only(item string, names []string) (string, bool) {
	item = plain.Replace(item)
	if len(names) > 0 && docNumberRE.MatchString(names[0]) {
		found := docNumberRE.FindAllString(strings.ToUpper(item), -1)
		return strings.Join(found, " "), len(found) == 1
	}
	item = docIDRE.ReplaceAllString(strings.Join(strings.Fields(item), ""), "")
	names = slices.Clone(names)
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) }) // the longer name first: a part of it is not a second name
	found := ""
	for _, n := range names {
		if !strings.Contains(item, n) {
			continue
		}
		if found != "" {
			return "", false
		}
		found, item = n, strings.ReplaceAll(item, n, "\x00")
	}
	if found == "" || !aloneRE.MatchString(item) {
		return "", false
	}
	return found, true
}

func set(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
	return slices.Compact(out)
}
