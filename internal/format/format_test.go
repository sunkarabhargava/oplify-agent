package format

import (
	"strings"
	"testing"
)

func TestMarkdownToTelegramHTML(t *testing.T) {
	in := "### Daily Brief\n- **Go 1.27:** Check [release notes](https://go.dev/doc) & `go test`\n- *Note:* 2 * 3 < 10\n\n```go\nfmt.Println(\"<hi>\")\n```"
	got := MarkdownToTelegramHTML(in)

	wantParts := []string{
		"<b>Daily Brief</b>",
		`• <b>Go 1.27:</b> Check <a href="https://go.dev/doc">release notes</a> &amp; <code>go test</code>`,
		"• <i>Note:</i> 2 * 3 &lt; 10",
		"<pre><code>fmt.Println(&#34;&lt;hi&gt;&#34;)</code></pre>",
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in output:\n%s", want, got)
		}
	}
}

func TestMarkdownToEmailHTML(t *testing.T) {
	got := MarkdownToEmailHTML("AI & Go <Brief>", "## Top News\n1. **Item One**\n2. [Link](https://example.com)")
	wantParts := []string{
		"AI &amp; Go &lt;Brief&gt;",
		"<h3 ",
		"Top News</h3>",
		"<ol ",
		"<b>Item One</b>",
		`href="https://example.com"`,
	}
	for _, want := range wantParts {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in email HTML:\n%s", want, got)
		}
	}
}
