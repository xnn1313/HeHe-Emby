package display

import (
	"regexp"
	"strings"
)

// SanitizeCSS strips dangerous constructs from admin-supplied custom CSS:
// @import and other at-rules with URLs, url(...) references, javascript:
// and expression() payloads, and any </style> breakout. Selectors and
// plain declarations pass through. This is defense-in-depth for a value
// that is injected into a <style> element; it is not a full CSS parser.
func SanitizeCSS(css string) string {
	if len(css) > 64*1024 {
		css = css[:64*1024]
	}
	// Remove style-element breakouts and HTML comments.
	css = regexp.MustCompile(`(?i)</\s*style[^>]*>`).ReplaceAllString(css, "")
	css = regexp.MustCompile(`(?s)<!--.*?-->`).ReplaceAllString(css, "")
	// No angle brackets at all: CSS never needs them, and they only
	// serve HTML breakout attempts.
	css = strings.NewReplacer("<", "", ">", "").Replace(css)
	// Remove @import rules (with or without url()).
	css = regexp.MustCompile(`(?i)@import[^;{]*;`).ReplaceAllString(css, "")
	// Remove url(...) references entirely.
	css = regexp.MustCompile(`(?i)url\s*\([^)]*\)`).ReplaceAllString(css, "none")
	// Remove scriptable payloads.
	css = regexp.MustCompile(`(?i)(javascript|vbscript|data)\s*:`).ReplaceAllString(css, "")
	css = regexp.MustCompile(`(?i)expression\s*\([^)]*\)`).ReplaceAllString(css, "none")
	css = regexp.MustCompile(`(?i)behavior\s*:[^;}]*(;|})`).ReplaceAllString(css, "$1")
	css = regexp.MustCompile(`(?i)-moz-binding\s*:[^;}]*(;|})`).ReplaceAllString(css, "$1")
	return strings.TrimSpace(css)
}
