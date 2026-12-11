package session

import (
	"net/url"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var summaryParser = goldmark.DefaultParser()

// markdownSummary extracts visible text, not link destinations. Parse before
// truncating: a single destination can be longer than the entire preview.
func markdownSummary(s string) (plain string, hasLink bool) {
	src := []byte(s)
	doc := summaryParser.Parse(text.NewReader(src))
	var b strings.Builder
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			if node.Type() == ast.TypeBlock {
				b.WriteByte(' ')
			}
			return ast.WalkContinue, nil
		}
		switch n := node.(type) {
		case *ast.Link, *ast.Image:
			hasLink = true // the children supply the label or alt text
		case *ast.AutoLink:
			b.Write(n.Label(src))
		case *ast.Text:
			v := n.Value(src)
			if !n.IsRaw() && n.Parent().Kind() != ast.KindCodeSpan {
				v = util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(v)))
			}
			b.Write(v)
			if n.SoftLineBreak() || n.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(n.Value)
		case *ast.CodeBlock, *ast.FencedCodeBlock, *ast.HTMLBlock:
			b.Write(node.Lines().Value(src))
		case *ast.RawHTML:
			b.Write(n.Segments.Value(src))
		}
		return ast.WalkContinue, nil
	})
	return b.String(), hasLink
}

func summaryTitle(s string) string {
	// Leave ordinary prompt text (including literal brackets and code) alone.
	if strings.Contains(s, "[") {
		if plain, linked := markdownSummary(s); linked {
			s = plain
		}
	}
	if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "http://") {
		end := strings.IndexFunc(s, unicode.IsSpace)
		if end < 0 {
			end = len(s)
		}
		if u, err := url.Parse(s[:end]); err == nil && u.Host != "" && (u.RawQuery != "" || u.Fragment != "") {
			s = u.Host + u.EscapedPath() + s[end:]
		}
	}
	return truncateTitle(s)
}
