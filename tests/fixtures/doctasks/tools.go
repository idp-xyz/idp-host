package doctasks

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"idp-host/tests/fixtures/fakemcp"
)

// The names of the two tools.
const (
	SearchTool = "docs_search"
	ReadTool   = "docs_read"
)

const (
	defaultHits = 8
	maxHits     = 20
	titleWeight = 5
)

// index counts the terms of the documents: whole words and numbers, the parts of a hyphenated number, and the pairs of neighbouring Chinese characters.
type index struct {
	docs  []Doc
	terms []map[string]float64
	sizes []float64
	seen  map[string]int // in how many documents a term is
	mean  float64
}

var wordRE = regexp.MustCompile(`[a-z0-9]+(?:-[a-z0-9]+)*|\p{Han}+`)

func terms(text string) (out []string) {
	for _, w := range wordRE.FindAllString(strings.ToLower(text), -1) {
		rs := []rune(w)
		if !unicode.Is(unicode.Han, rs[0]) {
			out = append(out, w)
			if parts := strings.Split(w, "-"); len(parts) > 1 {
				out = append(out, parts...)
			}
			continue
		}
		for i := 0; i+1 < len(rs); i++ {
			out = append(out, string(rs[i:i+2]))
		}
	}
	return out
}

func newIndex(docs []Doc) *index {
	x := &index{docs: docs, seen: map[string]int{}}
	for _, d := range docs {
		count := map[string]float64{}
		text := terms(d.Text)
		for _, t := range text {
			count[t]++
		}
		for _, t := range terms(d.Title) {
			count[t] += titleWeight
		}
		for t := range count {
			x.seen[t]++
		}
		x.terms, x.sizes = append(x.terms, count), append(x.sizes, float64(len(text)))
		x.mean += float64(len(text)) / float64(len(docs))
	}
	return x
}

// Search returns the documents that score best for the query over title and text (BM25), the best first.
func (c *Corpus) Search(query string, limit int) []Doc {
	if limit <= 0 {
		limit = defaultHits
	}
	x := c.index
	type hit struct {
		doc   int
		score float64
	}
	var hits []hit
	asked := terms(query)
	slices.Sort(asked) // a sum of floats depends on its order
	asked = slices.Compact(asked)
	for i := range x.docs {
		score := 0.0
		for _, t := range asked {
			if n := x.terms[i][t]; n > 0 {
				rare := math.Log(1 + (float64(len(x.docs)-x.seen[t])+0.5)/(float64(x.seen[t])+0.5))
				score += rare * n * 2.2 / (n + 1.2*(0.5+0.5*x.sizes[i]/x.mean))
			}
		}
		if score > 0 {
			hits = append(hits, hit{i, score})
		}
	}
	slices.SortFunc(hits, func(a, b hit) int { return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.doc, b.doc)) })
	var out []Doc
	for _, h := range hits[:min(len(hits), limit, maxHits)] {
		out = append(out, x.docs[h.doc])
	}
	return out
}

// Read returns a document by its id.
func (c *Corpus) Read(id string) (*Doc, bool) {
	i := slices.IndexFunc(c.Docs, func(d Doc) bool { return d.ID == strings.TrimSpace(id) })
	if i < 0 {
		return nil, false
	}
	return &c.Docs[i], true
}

// Tools are docs_search and docs_read for the fake gateway, both read-only, so that the HOST runs the calls of one step together.
func (c *Corpus) Tools() []fakemcp.Tool {
	safe := map[string]any{"readOnlyHint": true, "idempotentHint": true, "openWorldHint": false}
	return []fakemcp.Tool{
		{Name: SearchTool, Annotations: safe,
			Description: "在公司文档库里按关键词搜索，返回最相关的文档：编号、标题和一行摘录。摘录只说明文档的类型，具体内容要用 docs_read 读全文。",
			InputSchema: fmt.Sprintf(`{"type":"object","properties":{"query":{"type":"string","description":"关键词，例如名称、单号加文档类型"},"limit":{"type":"integer","minimum":1,"maximum":%d,"description":"最多返回几篇，缺省 %d"}},"required":["query"],"additionalProperties":false}`, maxHits, defaultHits),
			Handle: func(args map[string]any) (string, bool) {
				query, _ := args["query"].(string)
				if strings.TrimSpace(query) == "" {
					return "query 不能为空", true
				}
				limit, _ := args["limit"].(float64)
				hits := c.Search(query, int(limit))
				if len(hits) == 0 {
					return "没有找到相关的文档。", false
				}
				var b strings.Builder
				for _, d := range hits {
					fmt.Fprintf(&b, "%s｜%s｜%s\n", d.ID, d.Title, d.Excerpt)
				}
				return b.String(), false
			}},
		{Name: ReadTool, Annotations: safe, Description: "按编号读一篇文档的全文。",
			InputSchema: `{"type":"object","properties":{"id":{"type":"string","description":"docs_search 返回的编号，例如 doc-012"}},"required":["id"],"additionalProperties":false}`,
			Handle: func(args map[string]any) (string, bool) {
				id, _ := args["id"].(string)
				d, ok := c.Read(id)
				if !ok {
					return "没有编号为 " + id + " 的文档，编号以 docs_search 返回的为准", true
				}
				return d.Text, false
			}},
	}
}
