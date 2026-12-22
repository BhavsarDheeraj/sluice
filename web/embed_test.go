package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// banned is copy that must never appear in the portal or the client guide.
var banned = regexp.MustCompile(`(?i)subscription|fleet|claude code|codex|older names`)

func TestEmbeddedAssets(t *testing.T) {
	tests := []struct {
		name     string
		contains []string
		absent   []*regexp.Regexp
	}{
		{"index.html", []string{`src="/platform/app.js"`, `href="/platform/style.css"`, `href="/platform/icon.svg"`},
			// The CSP forbids inline script and style, so the shell must not carry any.
			[]*regexp.Regexp{regexp.MustCompile(`<script(?:\s[^>]*)?>[^<]+</script>`), regexp.MustCompile(`<style`), regexp.MustCompile(`\sstyle=`), regexp.MustCompile(`https?://`)}},
		{"app.js", []string{"/admin/api", "x-csrf-token", "{{SLUICE_BASE_URL}}"},
			[]*regexp.Regexp{regexp.MustCompile(`\sstyle=`), banned, regexp.MustCompile(`\beval\(|new Function\(`)}},
		{"style.css", []string{"--accent:", `:root[data-theme="light"]`},
			[]*regexp.Regexp{regexp.MustCompile(`@import|url\(\s*["']?https?:`)}},
		{"docs.md", []string{"{{SLUICE_BASE_URL}}", "with_structured_output", "bind_tools", "withStructuredOutput", "bindTools", "litellm", "/v1/embeddings", "responses.create"},
			[]*regexp.Regexp{banned, regexp.MustCompile(`(?i)ngrok`)}},
		{"icon.svg", []string{"<svg"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := fs.ReadFile(FS, tt.name)
			if err != nil {
				t.Fatal(err)
			}
			s := string(b)
			for _, want := range tt.contains {
				if !strings.Contains(s, want) {
					t.Errorf("missing %q", want)
				}
			}
			for _, re := range tt.absent {
				if loc := re.FindStringIndex(s); loc != nil {
					t.Errorf("unexpected %q matching %s", s[loc[0]:loc[1]], re)
				}
			}
		})
	}
}
