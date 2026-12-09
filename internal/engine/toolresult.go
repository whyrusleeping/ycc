package engine

import (
	"fmt"
	"unicode/utf8"
)

// Tool results enter the conversation whole, so one runaway result can fill
// the context window by itself: a failed git command once returned a 3.3 MB
// error repeating every path it was given, and the session could not continue.
// These caps are a backstop applied to every result, live and on replay; tools
// bound their own output far below them (Read 128 KiB, Bash 64 KiB). An error
// gets the smaller cap, since its useful part is short.
const (
	maxToolResultBytes      = 256 << 10
	maxToolErrorResultBytes = 32 << 10
)

// boundToolResult keeps content within its cap, holding the head and the tail
// (where a command's final error usually is) around a note of what was cut.
func boundToolResult(content string, isError bool) string {
	limit := maxToolResultBytes
	if isError {
		limit = maxToolErrorResultBytes
	}
	if len(content) <= limit {
		return content
	}
	tailBytes := limit / 4
	head := content[:runeStartAtOrBefore(content, limit-tailBytes)]
	tail := content[runeStartAtOrAfter(content, len(content)-tailBytes):]
	return fmt.Sprintf("%s\n\n[… %d bytes omitted: this tool result was %d bytes, over the %d-byte limit for tool results …]\n\n%s",
		head, len(content)-len(head)-len(tail), len(content), limit, tail)
}

func runeStartAtOrBefore(s string, i int) int {
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

func runeStartAtOrAfter(s string, i int) int {
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}
