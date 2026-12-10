package tools

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/whyrusleeping/gollama"
	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/imagefit"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/sandbox"
)

const (
	maxReadBytes          = 128 * 1024
	maxReadSourceBytes    = 8 * 1024 * 1024
	maxReadLineBytes      = 64 * 1024
	maxReadLines          = 2000
	maxReadLineChars      = 2000
	maxReadNoticeBytes    = 8 * 1024 // reserve truthful range/digest/continuation metadata
	binarySampleBytes     = 8 * 1024
	maxBashBytes          = 64 * 1024
	defaultBashTimeout    = 2 * time.Minute
	maxBashTimeoutSeconds = 3600
	// maxDirEntries caps how many entries the Read tool lists when given a
	// directory path, mirroring the line-limit approach for files.
	maxDirEntries = 1000
	// maxMediaBytes caps the raw (pre-base64) size of an image/PDF the Read tool
	// will inline as a native content block. Providers reject very large media
	// (Anthropic ~5MB/image, ~32MB/PDF); we use a conservative shared limit and
	// tell the model to fall back to other tools past it.
	maxMediaBytes = 12 * 1024 * 1024
)

// imageMediaTypes maps a lower-case file extension to the image media type the
// Read tool returns it as. These are the formats the major LLM APIs accept
// natively as image content blocks.
var imageMediaTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
}

// Editing returns the file, Search, and shell tools (Read, Search, Write, Edit,
// Bash) without a control/finish tool — for open-ended modes (chat) where the
// agent yields naturally rather than declaring the task complete. When ws.Jobs
// is set, job discovery/progress/result/wait/cancellation tools are included too
// and Bash gains run_in_background.
func Editing(ws *Workspace) []*gollama.Tool {
	ts := append([]*gollama.Tool{readFile(ws), search(ws), writeFile(ws), editFile(ws), bash(ws)}, Web()...)
	if ws.Jobs != nil {
		ts = append(ts, JobTools(ws)...)
	}
	return ts
}

// Worker returns the standard worker tool set scoped to ws: the editing
// tools plus finish, the control tool that ends the agent loop with a report, and
// report_blocked, the structured escalation control tool for when the agent cannot
// responsibly proceed without a decision that isn't its to make.
func Worker(ws *Workspace) []*gollama.Tool {
	return append(Editing(ws), SubagentFinish(), ReportBlocked())
}

func readFile(ws *Workspace) *gollama.Tool {
	return &gollama.Tool{
		Name: "Read",
		Description: "Read numbered text (up to 2000 lines/128 KiB; inspect truncation metadata), native images/PDFs, " +
			"or up to 1000 directory entries. Paths may be absolute outside the workspace or workspace-relative. " +
			"Use offset/limit for text windows. Regular files up to 8 MiB report full-content source_revision " +
			"for Write overwrite; projection_sha256 is not a source revision.",
		Params: obj(map[string]any{
			"file_path": strProp("absolute path to the file (or relative to the workspace root)"),
			"offset":    map[string]any{"type": "integer", "minimum": 1, "description": "1-based line number to start reading from (optional; text files only)"},
			"limit":     map[string]any{"type": "integer", "minimum": 1, "maximum": maxReadLines, "description": "maximum number of lines to read (optional; text files only; maximum 2000)"},
		}, "file_path"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			fp, ok := getString(params, "file_path")
			if !ok {
				return errResult("Read: missing 'file_path'"), nil
			}
			if err := ctx.Err(); err != nil {
				return errResult("Read: %v", err), nil
			}
			abs, err := ws.resolveRead(fp)
			if err != nil {
				return errResult("Read: %v", err), nil
			}

			// Reject known special files before opening them. This is only an
			// optimization: the descriptor is opened nonblocking and validated
			// again because the path can be replaced between Stat and OpenFile.
			preInfo, err := os.Stat(abs)
			if err != nil {
				return errResult("Read: %v", err), nil
			}
			if !preInfo.Mode().IsRegular() && !preInfo.IsDir() {
				return unsupportedReadFile(fp, preInfo), nil
			}
			f, err := os.OpenFile(abs, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				return errResult("Read: %v", err), nil
			}
			defer f.Close()
			info, err := f.Stat()
			if err != nil {
				return errResult("Read: %v", err), nil
			}
			if info.IsDir() {
				return readDir(ctx, f, fp), nil
			}
			if !info.Mode().IsRegular() {
				return unsupportedReadFile(fp, info), nil
			}

			sourceRevision := ""
			if info.Size() <= maxReadSourceBytes {
				sourceRevision, err = fullContentRevision(ctx, f)
				if err != nil {
					return errResult("Read: %v", err), nil
				}
			}

			// Images and PDFs are handed to the model as native content blocks
			// rather than as numbered text, which would be meaningless binary.
			if res, handled := readMedia(ctx, f, info, fp, sourceRevision); handled {
				return res, nil
			}
			start := getInt(params, "offset", 1)
			limit := getInt(params, "limit", maxReadLines)
			return readTextWindow(ctx, f, info.Size(), fp, start, limit, sourceRevision), nil
		},
	}
}

func fullContentRevision(ctx context.Context, f *os.File) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(&contextReader{ctx: ctx, r: f}, maxReadSourceBytes+1))
	if err != nil {
		return "", err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	if n > maxReadSourceBytes {
		return "", nil
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readMedia classifies the opened file by extension and, if it is an image or PDF,
// reads and base64-encodes it within maxMediaBytes, returning a native content
// block (Images for images, Documents for PDFs). The boolean reports whether the
// file was handled as media; false means the caller should read it as text.
//
// fp is the caller-supplied display path used in the text note. Errors (too big,
// unreadable) are returned as media-handled error results so the model gets a
// clear message rather than a binary text dump.
func readMedia(ctx context.Context, f *os.File, info os.FileInfo, fp, sourceRevision string) (*gollama.ToolResult, bool) {
	ext := strings.ToLower(filepath.Ext(f.Name()))
	mediaType, isImage := imageMediaTypes[ext]
	isPDF := ext == ".pdf"
	if !isImage && !isPDF {
		return nil, false
	}
	if info.Size() > maxMediaBytes {
		return errResult("Read: %s is %d bytes, too large to inline (limit %d). Use Bash for metadata, or extract/convert it first.",
			fp, info.Size(), maxMediaBytes), true
	}
	data, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, r: f}, maxMediaBytes+1))
	if err != nil {
		return errResult("Read: %v", err), true
	}
	if len(data) > maxMediaBytes {
		return errResult("Read: %s grew beyond the %d-byte inline limit. Use Bash for metadata, or extract/convert it first.",
			fp, maxMediaBytes), true
	}
	revisionNote := sourceRevisionNote(sourceRevision, info.Size())
	if len(data) == 0 {
		return okResult("(file is empty)\n" + revisionNote), true
	}
	if isPDF {
		return &gollama.ToolResult{
			Content: fmt.Sprintf("Read PDF %s (%d bytes); its pages are attached as a document.\n%s", fp, len(data), revisionNote),
			Documents: []gollama.Document{{
				Base64:    base64.StdEncoding.EncodeToString(data),
				MediaType: "application/pdf",
				Title:     filepath.Base(f.Name()),
			}},
		}, true
	}
	// Bound pixel dimensions so accumulated history never trips the provider's
	// strict many-image cap (see imagefit). Undecodable files pass through
	// unchanged; the provider reports what it makes of them.
	sizeNote := ""
	if fitted, err := imagefit.Fit(data, mediaType, imagefit.MaxEdge); err == nil && fitted.Resized {
		sizeNote = fmt.Sprintf(", downscaled to %dx%d for the model", fitted.Width, fitted.Height)
		data, mediaType = fitted.Data, fitted.MediaType
	}
	return &gollama.ToolResult{
		Content: fmt.Sprintf("Read image %s (%d bytes, %s%s); it is attached.\n%s", fp, len(data), mediaType, sizeNote, revisionNote),
		Images:  []string{base64.StdEncoding.EncodeToString(data)},
	}, true
}

func sourceRevisionNote(revision string, size int64) string {
	if revision != "" {
		return fmt.Sprintf("source_revision (full-content sha256): %s", revision)
	}
	if size > maxReadSourceBytes {
		return fmt.Sprintf("source_revision unavailable: source exceeds the %d-byte revision limit; use sha256sum via Bash", maxReadSourceBytes)
	}
	return "source_revision unavailable; use sha256sum via Bash"
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.r.Read(p)
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxErr
	}
	return n, err
}

type binaryDetector struct {
	pending []byte
	binary  bool
}

func (d *binaryDetector) add(p []byte) {
	if d.binary || len(p) == 0 {
		return
	}
	data := make([]byte, 0, len(d.pending)+len(p))
	data = append(data, d.pending...)
	data = append(data, p...)
	d.pending = d.pending[:0]
	for len(data) > 0 {
		if data[0] == 0 {
			d.binary = true
			return
		}
		if data[0] < utf8.RuneSelf {
			// Tabs, newlines, carriage returns, form feeds, escape codes,
			// and ordinary printable ASCII are all useful in text/log files.
			if data[0] < 0x20 && data[0] != '\t' && data[0] != '\n' &&
				data[0] != '\r' && data[0] != '\f' && data[0] != 0x1b {
				d.binary = true
				return
			}
			data = data[1:]
			continue
		}
		if !utf8.FullRune(data) {
			d.pending = append(d.pending, data...)
			return
		}
		_, size := utf8.DecodeRune(data)
		if size == 1 {
			d.binary = true
			return
		}
		data = data[size:]
	}
}

func (d *binaryDetector) finish() bool {
	return d.binary || len(d.pending) != 0
}

func readTextWindow(ctx context.Context, source io.Reader, size int64, fp string, start, limit int, sourceRevision string) *gollama.ToolResult {
	if start < 1 {
		start = 1
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxReadLines {
		limit = maxReadLines
	}
	lr := &io.LimitedReader{R: &contextReader{ctx: ctx, r: source}, N: maxReadSourceBytes}
	reader := bufio.NewReaderSize(lr, binarySampleBytes)
	sample, peekErr := reader.Peek(binarySampleBytes)
	if peekErr != nil && !errors.Is(peekErr, io.EOF) && !errors.Is(peekErr, bufio.ErrBufferFull) {
		return errResult("Read: %v", peekErr)
	}
	sample = append([]byte(nil), sample...) // Peek's buffer is reused while scanning lines.
	var sampleDetector binaryDetector
	sampleDetector.add(sample)
	if sampleDetector.binary {
		return binaryReadResult(fp, size, sample, sourceRevision)
	}
	if err := ctx.Err(); err != nil {
		return errResult("Read: %v", err)
	}

	var (
		out           strings.Builder
		line          []byte
		lineNumber    = 1
		shown         int
		lineHasBytes  bool
		lineTruncated bool
		reachedEOF    bool
		sourceLimited bool
		outputLimited bool
		detector      binaryDetector
	)
	for shown < limit {
		fragment, err := reader.ReadSlice('\n')
		detector.add(fragment)
		if detector.binary {
			return binaryReadResult(fp, size, sample, sourceRevision)
		}

		payload := fragment
		complete := !errors.Is(err, bufio.ErrBufferFull)
		terminated := complete && len(payload) > 0 && payload[len(payload)-1] == '\n'
		if terminated {
			payload = payload[:len(payload)-1]
		}
		if len(payload) > 0 {
			lineHasBytes = true
		}
		if lineNumber >= start && len(line) < maxReadLineBytes {
			remaining := maxReadLineBytes - len(line)
			if len(payload) > remaining {
				line = append(line, payload[:remaining]...)
				lineTruncated = true
			} else {
				line = append(line, payload...)
			}
		} else if lineNumber >= start && len(payload) > 0 {
			lineTruncated = true
		}

		if errors.Is(err, io.EOF) && lr.N == 0 {
			sourceLimited = true
			lineTruncated = true
		}
		if complete && (lineHasBytes || terminated) {
			if lineNumber >= start {
				if !appendReadLine(&out, lineNumber, line, lineTruncated) {
					outputLimited = true
					break
				}
				shown++
			}
			line = line[:0]
			lineHasBytes = false
			lineTruncated = false
			lineNumber++
		}

		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if !errors.Is(err, io.EOF) {
				return errResult("Read: %v", err)
			}
			reachedEOF = lr.N > 0
			break
		}
	}
	if reachedEOF && detector.finish() {
		return binaryReadResult(fp, size, sample, sourceRevision)
	}
	if err := ctx.Err(); err != nil {
		return errResult("Read: %v", err)
	}
	// When the requested line budget was exactly filled, peek one byte so the
	// result can truthfully distinguish "more" from an exact end-of-file.
	if !reachedEOF && !sourceLimited && !outputLimited && shown >= limit {
		if _, err := reader.Peek(1); errors.Is(err, io.EOF) {
			reachedEOF = lr.N > 0
		} else if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return errResult("Read: %v", err)
		}
	}
	if shown == 0 && reachedEOF {
		if lineNumber == 1 {
			return readWindowResult("(file is empty)\n", fp, size, start, 0, limit, true, false, 0, "", sourceRevision)
		}
		return readWindowResult(fmt.Sprintf("(offset %d is past end of file; %d lines total)\n", start, lineNumber-1), fp, size, start, 0, limit, true, false, lineNumber-1, "", sourceRevision)
	}
	continuation := ""
	if sourceLimited {
		note := fmt.Sprintf("… [source scan stopped at %d bytes; total line count is unknown; continue by source byte range]\n", maxReadSourceBytes)
		if out.Len()+len(note) <= maxReadBytes {
			out.WriteString(note)
		}
		cmd := fmt.Sprintf("dd if=%s bs=1 skip=%d count=%d status=none", shellQuoteArg(fp), maxReadSourceBytes, maxReadBytes)
		continuation = fmt.Sprintf("Next byte range (does not rescan the bounded prefix): Bash({command:%q})", cmd)
	}
	more := outputLimited || sourceLimited || !reachedEOF
	totalLines := -1
	if reachedEOF {
		totalLines = lineNumber - 1
	}
	return readWindowResult(out.String(), fp, size, start, shown, limit, reachedEOF, more, totalLines, continuation, sourceRevision)
}

func readWindowResult(body, fp string, size int64, start, shown, limit int, complete, more bool, totalLines int, continuation, sourceRevision string) *gollama.ToolResult {
	rangeText := "none"
	if shown > 0 {
		rangeText = fmt.Sprintf("%d-%d", start, start+shown-1)
	}
	totalText := "unknown (bounded source scan did not reach EOF)"
	if totalLines >= 0 {
		totalText = fmt.Sprintf("%d", totalLines)
	}
	next := start + shown
	if shown == 0 {
		next = start
	}
	revisionText := sourceRevisionNote(sourceRevision, size)
	makeFooter := func(digest string, projectionBytes int) string {
		footer := fmt.Sprintf("[Read %s: shown lines %s; total lines %s; source %d bytes; projection %d bytes; budgets %d lines/%d bytes; more: %t; projection_sha256 %s; %s]",
			fp, rangeText, totalText, size, projectionBytes, limit, maxReadBytes, more, digest, revisionText)
		if continuation != "" {
			footer += "\n" + continuation
		} else if more {
			footer += fmt.Sprintf("\nNext: Read({file_path:%q, offset:%d, limit:%d})", fp, next, limit)
		}
		return footer
	}
	footer := makeFooter(strings.Repeat("0", 64), len(body))
	// Keep metadata inside the advertised projection byte budget even when the
	// final source line itself exhausted the content allowance.
	budget := maxReadBytes - len(footer) - 1
	if budget < 0 {
		budget = 0
	}
	if len(body) > budget {
		body = body[:utf8PrefixLen([]byte(body), budget)]
	}
	digest := digestHex([]byte(body))
	footer = makeFooter(digest, len(body))
	res := okResult(body + footer)
	res.Structured = &OutputMetadata{CapturedBytes: size, CapturedLines: int64(totalLines), SHA256: digest, Truncated: more || !complete}
	return res
}

func shellQuoteArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func appendReadLine(out *strings.Builder, number int, line []byte, truncated bool) bool {
	// A byte retention boundary can split a final UTF-8 rune. The complete source
	// line was validated above, so trim only that incomplete retained suffix.
	for len(line) > 0 && !utf8.Valid(line) {
		line = line[:len(line)-1]
		truncated = true
	}
	text := string(line)
	if utf8.RuneCountInString(text) > maxReadLineChars {
		runes := []rune(text)
		text = string(runes[:maxReadLineChars])
		truncated = true
	}
	if truncated {
		text += "… [line truncated]"
	}
	formatted := fmt.Sprintf("%6d\t%s\n", number, text)
	if out.Len()+len(formatted)+maxReadNoticeBytes > maxReadBytes {
		note := "… [output truncated at 128 KiB; use offset/limit to read a narrower window]\n"
		out.WriteString(note)
		return false
	}
	out.WriteString(formatted)
	return true
}

func binaryReadResult(fp string, size int64, sample []byte, sourceRevision string) *gollama.ToolResult {
	mediaType := http.DetectContentType(sample)
	if strings.HasPrefix(mediaType, "text/") {
		mediaType = "application/octet-stream"
	}
	return okResult(fmt.Sprintf(
		"Read: %s contains binary data (size %d bytes, detected type %s); text was not returned. Use Bash with file(1) for metadata or xxd -l 256 for a bounded hex preview.\n%s",
		fp, size, mediaType, sourceRevisionNote(sourceRevision, size)))
}

func unsupportedReadFile(fp string, info os.FileInfo) *gollama.ToolResult {
	return errResult(
		"Read: %s is not a regular file or directory (mode %s); refusing to read from a pipe, device, or socket. Use Bash with stat or file(1) to inspect metadata.",
		fp, info.Mode())
}

// readDir lists a bounded number of immediate entries from an already-opened
// directory. Subdirectories are shown with a trailing '/' so the model can
// navigate. Reading maxDirEntries+1 avoids allocating an unbounded entry slice.
func readDir(ctx context.Context, dir *os.File, fp string) *gollama.ToolResult {
	if err := ctx.Err(); err != nil {
		return errResult("Read: %v", err)
	}
	entries, err := dir.ReadDir(maxDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return errResult("Read: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return errResult("Read: %v", err)
	}
	truncated := len(entries) > maxDirEntries
	if truncated {
		entries = entries[:maxDirEntries]
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	var b strings.Builder
	fmt.Fprintf(&b, "%s/\n", strings.TrimRight(fp, "/"))
	if len(entries) == 0 {
		b.WriteString("(directory is empty)\n")
		return okResult(b.String())
	}
	truncationNote := fmt.Sprintf("… [listing truncated after at most %d entries]\n", maxDirEntries)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return errResult("Read: %v", err)
		}
		name := e.Name()
		isDir := e.IsDir()
		if !isDir && e.Type()&os.ModeSymlink != 0 {
			// Preserve the directory marker for symlinks without following any
			// target for content. This metadata lookup is bounded by the entry cap.
			if info, err := os.Stat(filepath.Join(dir.Name(), name)); err == nil {
				isDir = info.IsDir()
			}
		}
		if isDir {
			name += "/"
		}
		if b.Len()+len(name)+1+len(truncationNote) > maxReadBytes {
			truncated = true
			break
		}
		fmt.Fprintf(&b, "%s\n", name)
	}
	if err := ctx.Err(); err != nil {
		return errResult("Read: %v", err)
	}
	if truncated {
		b.WriteString(truncationNote)
	}
	return okResult(b.String())
}

const (
	maxMutationReceiptBytes = 12 * 1024
	maxReceiptRegionLines   = 6
	maxReceiptLineChars     = 120
)

type mutationMetrics struct {
	Bytes int64 `json:"bytes"`
	Lines int64 `json:"lines"`
}

type mutationRegion struct {
	BeforeLines   string `json:"before_lines"`
	AfterLines    string `json:"after_lines"`
	BeforeExcerpt string `json:"before_excerpt"`
	AfterExcerpt  string `json:"after_excerpt"`
}

type mutationReceipt struct {
	Operation string           `json:"operation"`
	Path      string           `json:"path"`
	Before    *mutationMetrics `json:"before,omitempty"`
	After     mutationMetrics  `json:"after"`
	Revision  string           `json:"revision"`
	Region    *mutationRegion  `json:"changed_region,omitempty"`
}

// withNotice appends a coordination notice (see workspacelease overlaps) to a
// tool result.
func joinNotices(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "\n" + b
}

func withNotice(res *gollama.ToolResult, notice string) *gollama.ToolResult {
	if res != nil && notice != "" {
		res.Content += "\n" + notice
	}
	return res
}

func mutationResult(receipt mutationReceipt) *gollama.ToolResult {
	var b strings.Builder
	verb := receipt.Operation
	if verb == "create" {
		verb = "created"
	} else if verb == "overwrite" {
		verb = "overwrote"
	} else {
		verb = "edited"
	}
	fmt.Fprintf(&b, "%s %s\noperation: %s\n", verb, receipt.Path, receipt.Operation)
	if receipt.Before == nil {
		b.WriteString("before: absent\n")
	} else {
		fmt.Fprintf(&b, "before: %d bytes, %d lines\n", receipt.Before.Bytes, receipt.Before.Lines)
	}
	fmt.Fprintf(&b, "after: %d bytes, %d lines\nrevision (full-content sha256): %s",
		receipt.After.Bytes, receipt.After.Lines, receipt.Revision)
	if receipt.Region != nil {
		region := renderMutationRegion(*receipt.Region)
		if b.Len()+1+len(region) > maxMutationReceiptBytes {
			region = fmt.Sprintf("changed region: before %s -> after %s\n(excerpts omitted to keep the receipt bounded)",
				receipt.Region.BeforeLines, receipt.Region.AfterLines)
		}
		b.WriteByte('\n')
		b.WriteString(region)
	}
	res := okResult(b.String())
	res.Structured = &receipt
	return res
}

func newMutationRegion(start int, before, after string) *mutationRegion {
	return &mutationRegion{
		BeforeLines:   mutationLineRange(start, before),
		AfterLines:    mutationLineRange(start, after),
		BeforeExcerpt: mutationExcerpt(start, before),
		AfterExcerpt:  mutationExcerpt(start, after),
	}
}

func renderMutationRegion(region mutationRegion) string {
	return fmt.Sprintf("changed region: before %s -> after %s\nbefore:\n%s\nafter:\n%s",
		region.BeforeLines, region.AfterLines, region.BeforeExcerpt, region.AfterExcerpt)
}

func mutationLineRange(start int, text string) string {
	lines := lineCount([]byte(text))
	if lines <= 1 {
		return fmt.Sprintf("line %d", start)
	}
	return fmt.Sprintf("lines %d-%d", start, start+int(lines)-1)
}

func mutationExcerpt(start int, text string) string {
	if text == "" {
		return fmt.Sprintf("%6d\t(empty)", start)
	}
	lines := strings.Split(text, "\n")
	if strings.HasSuffix(text, "\n") {
		lines = lines[:len(lines)-1]
	}
	indexes := make([]int, 0, maxReceiptRegionLines)
	if len(lines) <= maxReceiptRegionLines {
		for i := range lines {
			indexes = append(indexes, i)
		}
	} else {
		for i := 0; i < maxReceiptRegionLines/2; i++ {
			indexes = append(indexes, i)
		}
		for i := len(lines) - maxReceiptRegionLines/2; i < len(lines); i++ {
			indexes = append(indexes, i)
		}
	}
	var b strings.Builder
	previous := -1
	for _, i := range indexes {
		if previous >= 0 && i != previous+1 {
			fmt.Fprintf(&b, "… [%d lines omitted]\n", i-previous-1)
		}
		line := []rune(lines[i])
		if len(line) > maxReceiptLineChars {
			line = append(line[:maxReceiptLineChars], []rune("… [truncated]")...)
		}
		fmt.Fprintf(&b, "%6d\t%s\n", start+i, string(line))
		previous = i
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func validRevision(revision string) bool {
	if len(revision) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(revision)
	return err == nil
}

// placeholderRevision reports an all-zero revision: a guess standing in for a
// revision the caller never read, which no real file content hashes to.
func placeholderRevision(revision string) bool {
	return strings.Trim(revision, "0") == ""
}

type mutationMetricCounter struct {
	bytes    int64
	newlines int64
	last     byte
}

func (c *mutationMetricCounter) Write(p []byte) (int, error) {
	c.bytes += int64(len(p))
	c.newlines += int64(bytes.Count(p, []byte{'\n'}))
	if len(p) > 0 {
		c.last = p[len(p)-1]
	}
	return len(p), nil
}

func revisionMetrics(ctx context.Context, source io.Reader) (mutationMetrics, string, error) {
	h := sha256.New()
	counter := &mutationMetricCounter{}
	buf := make([]byte, 32*1024)
	if _, err := io.CopyBuffer(io.MultiWriter(h, counter), &contextReader{ctx: ctx, r: source}, buf); err != nil {
		return mutationMetrics{}, "", err
	}
	lines := counter.newlines
	if counter.bytes > 0 && counter.last != '\n' {
		lines++
	}
	return mutationMetrics{Bytes: counter.bytes, Lines: lines}, hex.EncodeToString(h.Sum(nil)), nil
}

func existingRevisionMetrics(ctx context.Context, path string) (mutationMetrics, string, os.FileMode, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return mutationMetrics{}, "", 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return mutationMetrics{}, "", 0, err
	}
	if !info.Mode().IsRegular() {
		return mutationMetrics{}, "", 0, fmt.Errorf("not a regular file (mode %s)", info.Mode())
	}
	metrics, revision, err := revisionMetrics(ctx, f)
	return metrics, revision, info.Mode(), err
}

func createAtomicTemp(dir string, mode os.FileMode) (*os.File, error) {
	var token [16]byte
	for range 100 {
		if _, err := rand.Read(token[:]); err != nil {
			return nil, err
		}
		path := filepath.Join(dir, ".ycc-write-"+hex.EncodeToString(token[:]))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if os.IsExist(err) {
			continue
		}
		return f, err
	}
	return nil, fmt.Errorf("could not allocate a temporary file in %s", dir)
}

func atomicPublish(path string, data []byte, mode os.FileMode, createOnly bool) error {
	mode &= os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	tmp, err := createAtomicTemp(filepath.Dir(path), mode)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if !createOnly {
		if err := tmp.Chmod(mode); err != nil {
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	closed = true
	if createOnly {
		if err := os.Link(tmpName, path); err != nil {
			return err
		}
		return nil
	}
	return os.Rename(tmpName, path)
}

func writeFile(ws *Workspace) *gollama.Tool {
	return &gollama.Tool{
		Name: "Write",
		Description: "Write a whole file, creating parent directories. Default create refuses existing paths. " +
			"Overwrite requires the current full-content SHA-256 revision; stale revisions leave the file unchanged. " +
			"Paths are workspace-relative or absolute within the workspace/configured write roots.",
		Params: obj(map[string]any{
			"file_path": strProp("absolute path to the file (or relative to the workspace root)"),
			"content":   strProp("the full content to write to the file; an empty string creates an empty file"),
			"policy": map[string]any{
				"type": "string", "enum": []string{"create", "overwrite"},
				"description": "create (default) refuses existing paths; overwrite requires expected_revision",
			},
			"expected_revision": strProp("overwrite precondition: 64-character Read source_revision (not projection_sha256 or a placeholder), or sha256sum for larger files"),
		}, "file_path", "content"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			fp, ok := getString(params, "file_path")
			if !ok {
				return errResult("Write: missing 'file_path'"), nil
			}
			m, ok := params.(map[string]any)
			if !ok {
				return errResult("Write: invalid arguments"), nil
			}
			content, ok := m["content"].(string)
			if !ok {
				return errResult("Write: missing or invalid 'content'"), nil
			}
			policy := "create"
			if hasParam(params, "policy") {
				policy, ok = getString(params, "policy")
				if !ok {
					return errResult("Write: invalid 'policy'; use create or overwrite"), nil
				}
			}
			if policy != "create" && policy != "overwrite" {
				return errResult("Write: invalid 'policy'; use create or overwrite"), nil
			}
			if policy == "create" && hasParam(params, "expected_revision") {
				return errResult("Write: expected_revision is only valid with policy=overwrite"), nil
			}
			expectedRevision := ""
			if policy == "overwrite" {
				expectedRevision, ok = getString(params, "expected_revision")
				if !ok || !validRevision(expectedRevision) {
					return errResult("Write: policy=overwrite requires expected_revision as a 64-character full-content SHA-256 revision"), nil
				}
			}
			abs, err := ws.resolve(fp)
			if err != nil {
				return errResult("Write: %v", err), nil
			}
			if ws.WriteGate != nil {
				if err := ws.WriteGate(abs); err != nil {
					return errResult("Write: %v", err), nil
				}
			}
			release, claim, err := ws.acquireFileWrite(ctx, abs)
			if err != nil {
				return errResult("Write: %v", err), nil
			}
			defer release()
			if err := ctx.Err(); err != nil {
				return errResult("Write: %v", err), nil
			}
			data := []byte(content)
			unchanged := false
			receipt := mutationReceipt{
				Operation: policy,
				Path:      fp,
				After:     mutationMetrics{Bytes: int64(len(data)), Lines: lineCount(data)},
				Revision:  digestHex(data),
			}
			if policy == "create" {
				if _, err := os.Lstat(abs); err == nil {
					return errResult("Write: create policy refused existing path %s; use policy=overwrite with its current source_revision to replace it", fp), nil
				} else if !os.IsNotExist(err) {
					return errResult("Write: %v", err), nil
				}
				if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
					return errResult("Write: %v", err), nil
				}
				if err := atomicPublish(abs, data, 0o644, true); err != nil {
					if os.IsExist(err) {
						return errResult("Write: create policy refused existing path %s; file was not changed", fp), nil
					}
					return errResult("Write: %v", err), nil
				}
			} else {
				before, actualRevision, mode, err := existingRevisionMetrics(ctx, abs)
				if err != nil {
					return errResult("Write: overwrite requires an existing readable regular file: %v", err), nil
				}
				if !strings.EqualFold(expectedRevision, actualRevision) {
					if placeholderRevision(expectedRevision) {
						return errResult("Write: expected_revision %s is an all-zero placeholder, not a revision of %s; Read the file first and pass the source_revision it reports; file was not changed", expectedRevision, fp), nil
					}
					return errResult("Write: revision conflict for %s: expected %s, current source_revision is %s; file was not changed", fp, expectedRevision, actualRevision), nil
				}
				publishPath, err := filepath.EvalSymlinks(abs)
				if err != nil {
					return errResult("Write: %v", err), nil
				}
				receipt.Before = &before
				if err := atomicPublish(publishPath, data, mode, false); err != nil {
					return errResult("Write: %v", err), nil
				}
				unchanged = strings.EqualFold(digestHex(data), actualRevision)
			}
			notice := claim()
			release()
			// A byte-identical overwrite changed nothing to report.
			if ws.OnWrite != nil && !unchanged {
				notice = joinNotices(notice, ws.OnWrite(abs))
			}
			return withNotice(mutationResult(receipt), notice), nil
		},
	}
}

func editFile(ws *Workspace) *gollama.Tool {
	return &gollama.Tool{
		Name: "Edit",
		Description: "Replace one exact occurrence of old_string; include enough context to make it unique. " +
			"Missing or multiple matches fail unchanged. Returns a bounded changed-region receipt.",
		Params: obj(map[string]any{
			"file_path":  strProp("absolute path to the file (or relative to the workspace root)"),
			"old_string": strProp("the exact text to replace"),
			"new_string": strProp("the text to replace it with"),
		}, "file_path", "old_string", "new_string"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			fp, ok := getString(params, "file_path")
			if !ok {
				return errResult("Edit: missing 'file_path'"), nil
			}
			oldStr, ok := getString(params, "old_string")
			if !ok {
				return errResult("Edit: missing 'old_string'"), nil
			}
			m, ok := params.(map[string]any)
			if !ok {
				return errResult("Edit: invalid arguments"), nil
			}
			newStr, ok := m["new_string"].(string)
			if !ok {
				return errResult("Edit: missing or invalid 'new_string'"), nil
			}
			abs, err := ws.resolve(fp)
			if err != nil {
				return errResult("Edit: %v", err), nil
			}
			if ws.WriteGate != nil {
				if err := ws.WriteGate(abs); err != nil {
					return errResult("Edit: %v", err), nil
				}
			}
			if newStr == oldStr {
				return identicalEdit(fp, abs, oldStr), nil
			}
			release, claim, err := ws.acquireFileWrite(ctx, abs)
			if err != nil {
				return errResult("Edit: %v", err), nil
			}
			defer release()
			if err := ctx.Err(); err != nil {
				return errResult("Edit: %v", err), nil
			}
			info, err := os.Stat(abs)
			if err != nil {
				return errResult("Edit: %v", err), nil
			}
			if !info.Mode().IsRegular() {
				return errResult("Edit: %s is not a regular file (mode %s)", fp, info.Mode()), nil
			}
			data, err := os.ReadFile(abs)
			if err != nil {
				return errResult("Edit: %v", err), nil
			}
			text := string(data)
			count := strings.Count(text, oldStr)
			switch {
			case count == 0:
				return errResult("Edit: old_string not found in %s. %s", fp, editNotFoundHint(text, oldStr)), nil
			case count > 1:
				return errResult("Edit: old_string is not unique in %s (found %d matches); the search text must match exactly once — add more surrounding context to disambiguate", fp, count), nil
			}
			matchAt := strings.Index(text, oldStr)
			updated := text[:matchAt] + newStr + text[matchAt+len(oldStr):]
			publishPath, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return errResult("Edit: %v", err), nil
			}
			if err := atomicPublish(publishPath, []byte(updated), info.Mode(), false); err != nil {
				return errResult("Edit: %v", err), nil
			}
			notice := claim()
			release()
			if ws.OnWrite != nil {
				notice = joinNotices(notice, ws.OnWrite(abs))
			}
			startLine := 1 + strings.Count(text[:matchAt], "\n")
			receipt := mutationReceipt{
				Operation: "edit",
				Path:      fp,
				Before:    &mutationMetrics{Bytes: int64(len(data)), Lines: lineCount(data)},
				After:     mutationMetrics{Bytes: int64(len(updated)), Lines: lineCount([]byte(updated))},
				Revision:  digestHex([]byte(updated)),
				Region:    newMutationRegion(startLine, oldStr, newStr),
			}
			return withNotice(mutationResult(receipt), notice), nil
		},
	}
}

// bashTimeoutError rejects an out-of-range timeout_s; background says whether
// this Bash offers run_in_background, the remedy for a too-long timeout.
func bashTimeoutError(seconds int, background bool) *gollama.ToolResult {
	msg := fmt.Sprintf("bash: timeout_s must be between 1 and %d seconds, got %d", maxBashTimeoutSeconds, seconds)
	if hint := bashTimeoutHint(background); hint != "" && seconds > maxBashTimeoutSeconds {
		msg += ". " + hint
	}
	return errResult("%s", msg)
}

// identicalEdit answers an Edit whose old_string and new_string are equal
// without writing or claiming the file: when old_string matches exactly once
// the file already reads as requested, which is a no-op success; a missing or
// ambiguous match fails as any Edit would.
func identicalEdit(fp, abs, oldStr string) *gollama.ToolResult {
	info, err := os.Stat(abs)
	if err != nil {
		return errResult("Edit: %v", err)
	}
	if !info.Mode().IsRegular() {
		return errResult("Edit: %s is not a regular file (mode %s)", fp, info.Mode())
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return errResult("Edit: %v", err)
	}
	text := string(data)
	switch count := strings.Count(text, oldStr); {
	case count == 0:
		return errResult("Edit: old_string not found in %s. %s", fp, editNotFoundHint(text, oldStr))
	case count > 1:
		return errResult("Edit: old_string is not unique in %s (found %d matches); the search text must match exactly once — add more surrounding context to disambiguate", fp, count)
	}
	return okResult(fmt.Sprintf("Edit: no change to %s: old_string and new_string are identical and the file already contains that text once (source_revision %s).", fp, digestHex(data)))
}

func bash(ws *Workspace) *gollama.Tool {
	desc := "Run a command in a fresh shell at the workspace root; shell state does not persist. " +
		"Returns a UTF-8-safe stdout/stderr head/tail preview (64 KiB/2000 lines); longer output (up to 4 MiB) " +
		"is saved to a file the result names. Foreground timeout defaults to " +
		"120 seconds (maximum 3600); background jobs have no runtime limit unless timeout_s is set."
	params := map[string]any{
		"command": strProp("shell command to execute via 'sh -c'"),
		"timeout_s": map[string]any{
			"type": "integer", "minimum": 1, "maximum": maxBashTimeoutSeconds,
			"description": "maximum command runtime in seconds (foreground default 120; background commands have no runtime limit when omitted; maximum 3600)",
		},
	}
	if ws.Jobs != nil {
		desc += " Background is for independent overlap or watchers; otherwise stay foreground. Do not poll. "
		// Only the coordinator/pm/chat loop drains finished-job notifications at its
		// session Checkpoint, so its background reports are pushed automatically.
		// The implementer's loop has no checkpoint drain: wait can synchronize during
		// the run, and its exit lifecycle accounts any remaining completed reports.
		if bgAutoDelivered(ws) {
			desc += "Reports arrive automatically; wait when needed. Use job_output for output, kill_job to stop."
			params["run_in_background"] = BoolProp("start a background job and return its id (default false)")
		} else {
			desc += "Use wait for completion. Finishing this subagent stops/joins owned jobs unless an intentional " +
				"watcher and its purpose are listed in finish(handoff_jobs)."
			params["run_in_background"] = BoolProp("start a background job and return its id (default false)")
		}
	}
	if ws.Candidate != nil {
		desc += " candidate=true runs it (foreground only) in a scratch candidate tree of HEAD plus only this session's " +
			"changes, the tree spawn_reviewers reviews (line versions of shared files included), so other sessions' " +
			"in-progress work cannot break your build or tests; it is rebuilt as your changes change and removed after " +
			"a commit or review. Edit files in the workspace, not there. A command that starts alone in a clean checkout " +
			"gets a daemon-verified receipt bound to the tree's hash; reviewers of exactly that tree receive it and need not " +
			"re-run the same check, and any change to the tree voids it."
		params["candidate"] = BoolProp("run in this session's candidate tree instead of the shared worktree (default false)")
		params["candidate_paths"] = StrArrProp("with candidate: files to include whole although attribution leaves them out, " +
			"as in spawn_reviewers paths; omitted uses the current review paths")
	}
	return &gollama.Tool{
		Name:        "Bash",
		Description: desc,
		Params:      obj(params, "command"),
		Call:        bashCall(ws, false),
	}
}

// sandboxedBash is the reviewer's Bash tool. It runs only when the OS can make
// all source bytes and modes read-only; otherwise it fails closed and reviewers
// retain the non-shell Read and Search tools.
func sandboxedBash(ws *Workspace) *gollama.Tool {
	desc := "Inspect the read-only live workspace, or set source_bound=true to build/test an exact private " +
		"copy of the assigned Git tree with fresh caches. Only source-bound calls return a receipt_id proving " +
		"execution against that snapshot; ordinary calls do not. Source, caches, and outputs share a bounded " +
		"private scratch tree (4 GiB). Timeout defaults to 120 seconds (maximum 3600). If secure verification " +
		"cannot run on this host, it reports unavailable; the original worktree/index stay read-only."
	if sandbox.Available() != sandbox.None {
		desc += " NOTE: the workspace is mounted READ-ONLY for you — commands that try to write to, truncate, chmod, or delete from " +
			"the workspace will fail. That is expected; you are a reviewer, not an editor."
	} else {
		desc += " NOTE: no mechanism that protects both file bytes and modes is available, so reviewer Bash fails closed on this host."
	}
	return &gollama.Tool{
		Name:        "Bash",
		Description: desc,
		Params: obj(map[string]any{
			"command":      strProp("shell command to execute via 'sh -c'"),
			"source_bound": BoolProp("run with cwd set to the exact assigned Git tree; required for current-snapshot build/test provenance"),
			"timeout_s":    map[string]any{"type": "integer", "minimum": 1, "maximum": maxBashTimeoutSeconds, "description": "timeout in seconds (default 120, maximum 3600)"},
		}, "command"),
		Call: bashCall(ws, true),
	}
}

// reviewerScratch creates one private filesystem tree for a single sandboxed
// command. Build outputs, package caches, and compiler temporary files share its
// filesystem, which avoids cross-device renames while keeping shared caches and
// stale workspace artifacts out of fresh verification.
func reviewerScratch(root string) (string, []string, error) {
	bases := []string{os.TempDir(), "/var/tmp"}
	if cache, err := os.UserCacheDir(); err == nil {
		bases = append(bases, cache)
	}
	var lastErr error
	for _, base := range bases {
		if base == "" || withinRoot(base, root) {
			continue
		}
		scratch, err := os.MkdirTemp(base, "ycc-review-")
		if err != nil {
			lastErr = err
			continue
		}
		if withinRoot(scratch, root) || withinRoot(root, scratch) {
			_ = os.RemoveAll(scratch)
			lastErr = fmt.Errorf("scratch path overlaps workspace")
			continue
		}
		quota := filepath.Join(scratch, "quota")
		dirs := []string{"quota", "quota/tmp", "quota/cargo-home", "quota/cargo-target", "quota/cache", "quota/go-build", "quota/go-mod", "quota/go", "quota/source", "rootfs"}
		for _, dir := range dirs {
			if err := os.MkdirAll(filepath.Join(scratch, dir), 0o700); err != nil {
				_ = os.RemoveAll(scratch)
				return "", nil, err
			}
		}
		env := []string{
			"TMPDIR=" + filepath.Join(quota, "tmp"),
			"TMP=" + filepath.Join(quota, "tmp"),
			"TEMP=" + filepath.Join(quota, "tmp"),
			"XDG_CACHE_HOME=" + filepath.Join(quota, "cache"),
			"CARGO_HOME=" + filepath.Join(quota, "cargo-home"),
			"CARGO_TARGET_DIR=" + filepath.Join(quota, "cargo-target"),
			"GOCACHE=" + filepath.Join(quota, "go-build"),
			"GOMODCACHE=" + filepath.Join(quota, "go-mod"),
			"GOPATH=" + filepath.Join(quota, "go"),
			"YCC_REVIEW_SCRATCH=" + quota,
			"YCC_REVIEW_SOURCE=" + filepath.Join(quota, "source"),
		}
		return scratch, env, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no scratch base outside workspace")
	}
	return "", nil, lastErr
}

const (
	maxReviewTreeEntries  = 100_000
	maxReviewTreeMetadata = 64 << 20
)

// materializeReviewTree writes the exact blobs and modes named by tree without
// invoking Git's checkout machinery. In particular, no .gitattributes filter,
// export substitution, or mutable checkout configuration is consulted. The
// aggregate blob bytes, metadata, entry count, and every Git subprocess are
// bounded; gitlinks become empty directories, matching a checkout before its
// submodules are initialized.
func materializeReviewTree(ctx context.Context, root, tree, scratch string) error {
	if len(tree) != 40 && len(tree) != 64 {
		return fmt.Errorf("assigned review tree is unavailable")
	}
	if _, err := hex.DecodeString(tree); err != nil {
		return fmt.Errorf("assigned review tree is invalid")
	}
	env := reviewGitEnvironment()
	gitDirCmd := exec.CommandContext(ctx, "git", "-C", root, "rev-parse", "--absolute-git-dir")
	gitDirCmd.Env = env
	gitDirOut, err := gitDirCmd.Output()
	if err != nil {
		return fmt.Errorf("locate review object database: %w", err)
	}
	gitDir := strings.TrimSpace(string(gitDirOut))
	if gitDir == "" {
		return fmt.Errorf("locate review object database: empty path")
	}

	list := exec.CommandContext(ctx, "git", "--no-replace-objects", "--git-dir="+gitDir,
		"ls-tree", "-rz", "-l", "--full-tree", tree)
	list.Env = env
	stdout, err := list.StdoutPipe()
	if err != nil {
		return fmt.Errorf("list exact review tree: %w", err)
	}
	var stderr bytes.Buffer
	list.Stderr = &stderr
	if err := list.Start(); err != nil {
		return fmt.Errorf("list exact review tree: %w", err)
	}
	metadata, readErr := io.ReadAll(io.LimitReader(stdout, maxReviewTreeMetadata+1))
	waitErr := list.Wait()
	if readErr != nil {
		return fmt.Errorf("list exact review tree: %w", readErr)
	}
	if waitErr != nil {
		return fmt.Errorf("list exact review tree: %v (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	if len(metadata) > maxReviewTreeMetadata {
		return fmt.Errorf("review tree metadata exceeds %d bytes", maxReviewTreeMetadata)
	}
	if len(metadata) > 0 && metadata[len(metadata)-1] != 0 {
		return fmt.Errorf("malformed review tree listing")
	}

	source := filepath.Join(scratch, "staged-source")
	var total int64
	records := bytes.Split(bytes.TrimSuffix(metadata, []byte{0}), []byte{0})
	if len(metadata) == 0 {
		records = nil
	}
	if len(records) > maxReviewTreeEntries {
		return fmt.Errorf("review tree has more than %d entries", maxReviewTreeEntries)
	}
	for _, record := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, rawName, ok := bytes.Cut(record, []byte{'\t'})
		if !ok {
			return fmt.Errorf("malformed review tree entry")
		}
		fields := strings.Fields(string(header))
		if len(fields) != 4 {
			return fmt.Errorf("malformed review tree entry header")
		}
		mode, objectType, oid, sizeText := fields[0], fields[1], fields[2], fields[3]
		if len(oid) != 40 && len(oid) != 64 {
			return fmt.Errorf("invalid object ID in review tree entry")
		}
		if _, err := hex.DecodeString(oid); err != nil {
			return fmt.Errorf("invalid object ID in review tree entry")
		}
		name := string(rawName)
		clean := pathpkg.Clean(name)
		if name == "" || clean != name || pathpkg.IsAbs(name) || clean == ".." || strings.HasPrefix(clean, "../") {
			return fmt.Errorf("unsafe review tree path %q", name)
		}
		destination := filepath.Join(source, filepath.FromSlash(name))
		if !withinRoot(destination, source) {
			return fmt.Errorf("review tree path escaped source: %q", name)
		}
		if mode == "160000" && objectType == "commit" {
			if sizeText != "-" {
				return fmt.Errorf("malformed gitlink %q", name)
			}
			if err := os.MkdirAll(destination, 0o755); err != nil {
				return fmt.Errorf("materialize gitlink %q: %w", name, err)
			}
			continue
		}
		if objectType != "blob" || (mode != "100644" && mode != "100755" && mode != "120000") {
			return fmt.Errorf("unsupported review tree entry %s %s at %q", mode, objectType, name)
		}
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil || size < 0 || size > sandbox.ReviewerScratchBytes-total {
			return fmt.Errorf("review tree blobs exceed %d bytes", sandbox.ReviewerScratchBytes)
		}
		total += size
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return fmt.Errorf("create review tree parent: %w", err)
		}
		if mode == "120000" {
			var target bytes.Buffer
			if err := copyReviewBlob(ctx, env, gitDir, oid, size, &target); err != nil {
				return fmt.Errorf("read symlink %q: %w", name, err)
			}
			if strings.IndexByte(target.String(), 0) >= 0 {
				return fmt.Errorf("symlink %q contains NUL", name)
			}
			if err := os.Symlink(target.String(), destination); err != nil {
				return fmt.Errorf("materialize symlink %q: %w", name, err)
			}
			continue
		}
		perm := os.FileMode(0o644)
		if mode == "100755" {
			perm = 0o755
		}
		file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if err != nil {
			return fmt.Errorf("create review blob %q: %w", name, err)
		}
		copyErr := copyReviewBlob(ctx, env, gitDir, oid, size, file)
		closeErr := file.Close()
		if copyErr != nil {
			return fmt.Errorf("materialize review blob %q: %w", name, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close review blob %q: %w", name, closeErr)
		}
		if err := os.Chmod(destination, perm); err != nil {
			return fmt.Errorf("set review blob mode %q: %w", name, err)
		}
	}
	return nil
}

func reviewGitEnvironment() []string {
	env := make([]string, 0, len(os.Environ())+4)
	for _, item := range credenv.Scrub(os.Environ()) {
		if strings.HasPrefix(item, "GIT_") {
			continue
		}
		env = append(env, item)
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0")
}

func copyReviewBlob(ctx context.Context, env []string, gitDir, oid string, expected int64, destination io.Writer) error {
	if len(oid) != 40 && len(oid) != 64 {
		return fmt.Errorf("invalid blob object ID")
	}
	if _, err := hex.DecodeString(oid); err != nil {
		return fmt.Errorf("invalid blob object ID")
	}
	cmd := exec.CommandContext(ctx, "git", "--no-replace-objects", "--git-dir="+gitDir, "cat-file", "blob", oid)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	written, copyErr := io.Copy(destination, io.LimitReader(stdout, expected+1))
	if written > expected {
		_ = cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if copyErr != nil {
		return copyErr
	}
	if written != expected {
		return fmt.Errorf("blob size mismatch: listed %d, read %d", expected, written)
	}
	if waitErr != nil {
		return fmt.Errorf("cat-file: %v (%s)", waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func cleanupReviewerScratch(root string) error {
	// A build script can tighten permissions inside scratch. Restore directory
	// traversal without following symlinks, then remove the complete private tree.
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(root)
}

func newReviewReceiptID() (string, error) {
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", err
	}
	return "rv_" + hex.EncodeToString(token[:]), nil
}

func reviewExecutionResult(err error, ctxErr error) string {
	if errors.Is(ctxErr, context.DeadlineExceeded) {
		return "timed out"
	}
	if err == nil {
		return "exit 0"
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return fmt.Sprintf("exit %d", exit.ExitCode())
	}
	return "execution error: " + err.Error()
}

// bashElapsedThreshold is the runtime from which a foreground Bash result
// states how long the command took, so agents see build and test latency
// without trivial commands getting the extra line.
var bashElapsedThreshold = 5 * time.Second

// bashCall builds the Call closure shared by bash() and sandboxedBash(). When
// sandboxed is true the command is wrapped by sandbox.Command so the workspace is
// read-only; otherwise it runs as a plain `sh -c`. The process-group/timeout/
// truncation handling is identical in both cases.
func bashCall(ws *Workspace, sandboxed bool) func(context.Context, any) (*gollama.ToolResult, error) {
	return func(ctx context.Context, params any) (toolRes *gollama.ToolResult, toolErr error) {
		cmdStr, ok := getString(params, "command")
		if !ok {
			return errResult("bash: missing 'command'"), nil
		}
		sourceBound := sandboxed && getBool(params, "source_bound", false)
		reviewSnapshot, reviewTree := ws.reviewIdentity()
		if sandboxed && sandbox.Available() == sandbox.None {
			if sourceBound {
				return errResult("bash: source-bound verification unavailable: no sandbox that protects source bytes and modes is available on this host"), nil
			}
			return errResult("bash: reviewer shell unavailable: no sandbox that protects workspace bytes and modes is available on this host; use Read and Search"), nil
		}
		if sourceBound && !sandbox.BuildCapable() {
			return errResult("bash: source-bound verification unavailable: sandbox %s cannot safely support compiler operations on this host", sandbox.Available()), nil
		}
		candidate := !sandboxed && getBool(params, "candidate", false)
		if candidate && ws.Candidate == nil {
			return errResult("bash: candidate is not available in this session"), nil
		}
		if candidate && getBool(params, "run_in_background", false) {
			return errResult("bash: candidate runs only in the foreground; drop run_in_background, or run the command without candidate"), nil
		}
		// Start a background command as a job and return its id immediately. Not offered to the sandboxed reviewer Bash.
		if !sandboxed && getBool(params, "run_in_background", false) {
			if ws.Jobs == nil || ws.Emitter == nil {
				return errResult("bash: run_in_background is not available in this session"), nil
			}
			var timeout time.Duration
			if hasParam(params, "timeout_s") {
				timeoutSeconds := getInt(params, "timeout_s", 0)
				if timeoutSeconds < 1 || timeoutSeconds > maxBashTimeoutSeconds {
					return bashTimeoutError(timeoutSeconds, true), nil
				}
				timeout = time.Duration(timeoutSeconds) * time.Second
			}
			var job *jobs.Job
			var outputFile string
			if ws.JobSupervisor != nil {
				var err error
				if job, outputFile, err = startSupervisedBash(ws, cmdStr, timeout); err != nil {
					return errResult("bash: %v", err), nil
				}
			} else {
				job, outputFile = startBackgroundBash(ws, cmdStr, timeout)
			}
			if job == nil {
				return errResult("bash: session is shutting down; background job was not started"), nil
			}
			artifactNote := ""
			if outputFile != "" {
				artifactNote = fmt.Sprintf("\nIts output is written to %s while it runs (up to 4 MiB); Read, grep, or tail it.", outputFile)
			}
			if notice := ws.outputEvictionNotice(); notice != "" {
				artifactNote += "\n" + notice
			}
			if bgAutoDelivered(ws) {
				return okResult(fmt.Sprintf("started background job %s: %s\nIt runs in the background — do NOT poll it. "+
					"Its report arrives automatically when it finishes, or call wait([%q]) when you need the result; "+
					"use job_output(%q) to peek at partial output.%s", job.ID(), cmdStr, job.ID(), job.ID(), artifactNote)), nil
			}
			return okResult(fmt.Sprintf("started background job %s: %s\nIt runs in the background — do NOT poll it. "+
				"Call wait([%q]) to retrieve its report when you need the result; "+
				"use job_output(%q) to peek at partial output.%s", job.ID(), cmdStr, job.ID(), job.ID(), artifactNote)), nil
		}
		timeout := defaultBashTimeout
		if hasParam(params, "timeout_s") {
			timeoutSeconds := getInt(params, "timeout_s", 0)
			if timeoutSeconds < 1 || timeoutSeconds > maxBashTimeoutSeconds {
				return bashTimeoutError(timeoutSeconds, !sandboxed && ws.Jobs != nil && ws.Emitter != nil), nil
			}
			timeout = time.Duration(timeoutSeconds) * time.Second
		}
		// Shell commands deliberately do not take the worktree mutation lease:
		// most are reads/builds/tests, and serializing every command across
		// sessions and agents costs far more than the rare clobber it prevents.
		// Their writes are attributed afterwards instead (see shellclaims.go).
		// A candidate command runs outside the shared worktree, so it is not
		// registered as a worktree shell: its writes land in the candidate tree,
		// and a long build there does not mark other sessions' shells as
		// overlapping.
		var candidateRun *CandidateRun
		if candidate {
			run, err := ws.Candidate(ctx, getStringSlice(params, "candidate_paths"), hasParam(params, "candidate_paths"))
			if err != nil {
				return errResult("bash: candidate tree unavailable: %v", err), nil
			}
			defer run.Release()
			candidateRun = run
		} else if !sandboxed {
			before := ws.snapshotShell(cmdStr, false)
			defer func() { toolRes = withNotice(toolRes, ws.claimShellChanges(before)) }()
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		var (
			cmd        *exec.Cmd
			mechanism  = sandbox.None
			scratch    string
			scratchEnv []string
			receiptID  string
			signalRead *os.File
			signalPath string
		)
		workingDir := ws.Root
		if candidateRun != nil {
			workingDir = candidateRun.Dir
		}
		if sandboxed {
			var err error
			scratch, scratchEnv, err = reviewerScratch(ws.Root)
			if err != nil {
				return errResult("bash: cannot create private reviewer scratch: %v", err), nil
			}
			defer func() { _ = cleanupReviewerScratch(scratch) }()
			script := cmdStr
			if sourceBound {
				if err := materializeReviewTree(cctx, ws.Root, reviewTree, scratch); err != nil {
					return errResult("bash: source-bound verification unavailable: %v", err), nil
				}
				workingDir = filepath.Join(scratch, "quota", "source")
				receiptID, err = newReviewReceiptID()
				if err != nil {
					return errResult("bash: source-bound verification unavailable: create execution receipt: %v", err), nil
				}
			}
			signalRead, signalPath, err = sandbox.NewStartupPipe(scratch)
			if err != nil {
				return errResult("bash: cannot create confinement startup signal: %v", err), nil
			}
			defer signalRead.Close()
			// The confined helper opens the private FIFO as FD 3. One byte written
			// after the final shell exec proves the reviewed command actually started.
			script = "printf x >&3 || exit 125; exec 3>&-\n" + script
			commandEnv := credenv.Scrub(os.Environ())
			commandEnv = append(commandEnv, ws.Env...)
			commandEnv = append(commandEnv, scratchEnv...)
			capability := "unavailable"
			if sourceBound {
				capability = "exact_git_tree"
			} else if sandbox.BuildCapable() && reviewTree != "" {
				capability = "set_source_bound_true_to_materialize"
			}
			commandEnv = append(commandEnv,
				"YCC_REVIEW_SNAPSHOT_ID="+reviewSnapshot,
				"YCC_REVIEW_TREE="+reviewTree,
				"YCC_REVIEW_SOURCE_STATUS="+capability,
			)
			cmd, mechanism = sandbox.Command(cctx, ws.Root, scratch, workingDir, signalPath, script, commandEnv)
		} else {
			cmd = exec.CommandContext(cctx, "sh", "-c", cmdStr)
			cmd.Env = append(credenv.Scrub(os.Environ()), ws.Env...)
		}
		cmd.Dir = workingDir
		// Run the command in its own process group so cancellation covers ordinary
		// pipelines. Build-capable reviewer mechanisms additionally supervise a PID
		// namespace, which also contains setsid/double-fork descendants until Wait.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error {
			// Negative pid => signal the entire process group.
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		// A grandchild that escapes the kill (e.g. a daemon that calls setsid)
		// can inherit and hold the output pipe open, so CombinedOutput's read
		// never reaches EOF and blocks forever despite the timeout
		// (golang/go#23019). WaitDelay bounds that wait: once the process has
		// exited, Wait force-closes the pipe after this delay and returns.
		cmd.WaitDelay = 10 * time.Second
		capture := newCommandCapture()
		cmd.Stdout = capture
		cmd.Stderr = capture
		began := time.Now()
		err := cmd.Start()
		startErr := err
		executionRan := false
		if err == nil {
			err = cmd.Wait()
			if sandboxed {
				var signal [1]byte
				if n, readErr := signalRead.Read(signal[:]); n == 1 && readErr == nil && signal[0] == 'x' {
					executionRan = true
				}
			}
		}
		elapsed := time.Since(began)
		result := withNotice(commandResult(ws, capture), ws.outputEvictionNotice())
		executionOutcome := reviewExecutionResult(err, cctx.Err())
		if sourceBound && executionRan {
			ws.recordReviewExecution(reviewExecutionReceipt{
				ID: receiptID, Snapshot: reviewSnapshot, Tree: reviewTree,
				Command: cmdStr, Result: executionOutcome,
			})
		}
		if cctx.Err() == context.DeadlineExceeded {
			result.Content += fmt.Sprintf("\n[command timed out after %s]", timeout)
		}
		if err != nil && cctx.Err() != context.DeadlineExceeded {
			result.Content += fmt.Sprintf("\n[exit: %v]", err)
		}
		if elapsed >= bashElapsedThreshold {
			result.Content += fmt.Sprintf("\n[elapsed: %s]", FormatElapsed(elapsed))
		}
		if candidateRun != nil && candidateRun.Note != "" {
			result.Content += "\n[" + candidateRun.Note + "]"
		}
		if candidateRun != nil && candidateRun.Record != nil && startErr == nil {
			if note := candidateRun.Record(cmdStr, executionOutcome); note != "" {
				result.Content += "\n[" + note + "]"
			}
		}
		if sandboxed {
			snapshot := reviewSnapshot
			if snapshot == "" {
				snapshot = "unassigned"
			}
			cleanup := "private scratch cleaned after command"
			if cleanupErr := cleanupReviewerScratch(scratch); cleanupErr != nil {
				cleanup = "private scratch cleanup failed: " + cleanupErr.Error()
			}
			if sourceBound {
				result.Content += fmt.Sprintf("\n[review source: exact Git tree %s for assigned snapshot %s; sandbox %s; %s]", reviewTree, snapshot, mechanism, cleanup)
				if executionRan {
					result.Content += fmt.Sprintf("\n[review execution receipt: %s; command %q; result %s]", receiptID, cmdStr, executionOutcome)
				} else {
					result.Content += "\n[review execution receipt unavailable: confinement setup or shell startup failed before the command executed]"
				}
			} else {
				workspaceMode := "live read-only workspace"
				if mechanism == sandbox.None {
					workspaceMode = "live workspace; OS write confinement unavailable"
				}
				result.Content += fmt.Sprintf("\n[review inspection: %s; no source-bound verification claim; assigned snapshot %s; sandbox %s; %s]", workspaceMode, snapshot, mechanism, cleanup)
			}
		}
		return result, nil
	}
}

// bgAutoDelivered reports whether a background job's final report is pushed at a
// session checkpoint. Only the coordinator loop owns the Steer/Checkpoint that
// drains finished jobs; implementer jobs synchronize through wait during the run
// and are resolved at its exit boundary. A nil emitter is not auto-delivered.
func bgAutoDelivered(ws *Workspace) bool {
	return ws.Emitter != nil && ws.Emitter.Actor() == "coordinator"
}

// startBackgroundBash registers a background job for cmdStr, launches the process
// under the job's context (so kill_job / session end kill the whole process
// tree), streams its combined output into the job buffer, and emits job_started.
// A positive timeout bounds the command's total runtime; zero leaves it unbounded
// until kill_job or session end. A goroutine waits for exit and, if it is the one
// that finalized the job (i.e. the job was not killed first), emits job_finished
// exactly once.
func startBackgroundBash(ws *Workspace, cmdStr string, timeout time.Duration) (*jobs.Job, string) {
	owner := ws.Emitter.Actor()
	// Background shells are not treated as writers: like foreground Bash they
	// take no worktree lease and do not trip the mutating-job guard, so a long
	// build/test/watcher never blocks other sessions or agents.
	job, ok := ws.Jobs.TryStartTracked("bash", cmdStr, owner)
	if !ok {
		return nil, ""
	}
	// The capture streams to an output file, so it can be read while the job
	// runs; without one the report keeps only the job's tail.
	out, outErr := ws.createOutputFile(maxCapturedCommandBytes)
	file := &cappedFile{f: out}
	outputPath := ""
	if out != nil {
		outputPath = out.Name()
		ws.noteOutputFile(outputPath)
		job.SetOutputFile(outputPath)
		job.SetTerminationHint(outputTerminationHint(outputPath))
	}
	finishOutput := func(c *commandCapture) string {
		_, _, _, total, lines, digest, _ := c.snapshot()
		if out == nil {
			return fmt.Sprintf("[full output not retained: %v; captured %d bytes/%d lines, sha256 %s]", outErr, total, lines, digest)
		}
		closeErr := finishOutputFile(out)
		switch {
		case file.err != nil || closeErr != nil:
			err := file.err
			if err == nil {
				err = closeErr
			}
			return fmt.Sprintf("[output file %s is incomplete: write failed: %v; captured %d bytes/%d lines, sha256 %s]", outputPath, err, total, lines, digest)
		case total > maxCapturedCommandBytes:
			return fmt.Sprintf("[output file %s holds only the first %d bytes (the per-command limit); captured %d bytes/%d lines, sha256 %s]", outputPath, maxCapturedCommandBytes, total, lines, digest)
		}
		return fmt.Sprintf("[full output: %s: %d bytes/%d lines, sha256 %s]", outputPath, total, lines, digest)
	}
	started := map[string]any{"id": job.ID(), "kind": job.Kind(), "label": cmdStr, "mutates": job.Mutates()}
	if outputPath != "" {
		// A reopen restores it, so a later rendered report can check the file.
		started["output_file"] = outputPath
	}
	ws.Emitter.EmitAs(owner, event.JobStarted, started)

	cmdCtx := job.Context()
	cancelTimeout := func() {}
	if timeout > 0 {
		cmdCtx, cancelTimeout = context.WithTimeout(cmdCtx, timeout)
	}
	cmd := exec.CommandContext(cmdCtx, "sh", "-c", cmdStr)
	cmd.Dir = ws.Root
	cmd.Env = append(credenv.Scrub(os.Environ()), ws.Env...)
	capture := newCommandCapture()
	capture.headTailOnly = true // the output file holds the capture
	combined := io.MultiWriter(job.Writer(), capture, file)
	cmd.Stdout = combined
	cmd.Stderr = combined
	// Own process group so a kill or runtime timeout signals the whole tree
	// (shell + pipeline children), mirroring the foreground bashCall discipline.
	// There is no implicit 2-minute limit for background work: it is bounded only
	// when timeout_s was supplied, or by kill_job/session-end cancellation.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 10 * time.Second

	// Bracket the job for shell write attribution; claims land when it exits.
	before := ws.snapshotShell(cmdStr, true)
	if err := cmd.Start(); err != nil {
		cancelTimeout()
		ws.endShell(before)
		result := "exit: failed to start: " + err.Error()
		result += "\n" + finishOutput(capture)
		if job.Finish(jobs.Failed, result) {
			emitJobFinished(ws.Emitter, owner, job)
		}
		job.ExecutionComplete()
		return job, outputPath
	}
	go func() {
		defer job.ExecutionComplete()
		defer cancelTimeout()
		err := cmd.Wait()
		notice := ws.claimShellChanges(before)
		status := jobs.Done
		exitInfo := "exit 0"
		if err != nil && timeout > 0 && cmdCtx.Err() == context.DeadlineExceeded {
			status = jobs.Failed
			exitInfo = fmt.Sprintf("command timed out after %s", timeout)
		} else if err != nil {
			status = jobs.Failed
			if ee, ok := err.(*exec.ExitError); ok {
				exitInfo = fmt.Sprintf("exit %d", ee.ExitCode())
			} else {
				exitInfo = "exit error: " + err.Error()
			}
		}
		tail := job.Tail(20)
		result := exitInfo
		if strings.TrimSpace(tail) != "" {
			result += "\n" + tail
		}
		result += "\n" + finishOutput(capture)
		if notice != "" {
			result += "\n" + notice
		}
		// Finish returns false if the job was already killed (kill_job / session
		// end), in which case that path owns the job_finished emission.
		if job.Finish(status, result) {
			emitJobFinished(ws.Emitter, owner, job)
		}
	}()
	return job, outputPath
}

// emitJobFinished records a job_finished event for job tagged with the owner
// actor, carrying its final status and report tail.
func emitJobFinished(em *event.Emitter, owner string, job *jobs.Job) {
	rep := job.Report()
	ev := em.EmitAs(owner, event.JobFinished, WithElapsed(map[string]any{
		"id": rep.ID, "kind": rep.Kind, "label": rep.Label,
		"status": string(rep.Status), "tail": rep.Result,
	}, rep))
	if ev.Seq != 0 && em.Err() == nil {
		job.MarkRecorded()
	}
}

// Finish is the top-level control tool: it ends the agent loop and returns the
// final report. Session shutdown owns cleanup of any coordinator background jobs.
func Finish() *gollama.Tool {
	return &gollama.Tool{
		Name: "finish",
		Description: "Call when your assigned work is complete. Provide a concise report of what was done " +
			"and how it was verified. This ends your run and returns the report to the user. Do not finish just to " +
			"pass the time while your background jobs run: report progress and wait on them instead. Their completion " +
			"resumes you either way, so finishing never abandons them.",
		Params: obj(map[string]any{"report": strProp("summary of the work performed and its outcome")}, "report"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			report, _ := getString(params, "report")
			return &gollama.ToolResult{Content: "session finished", Structured: &Control{Stop: true, Report: report}}, nil
		},
	}
}

// SubagentFinish is the worker completion control. It carries an explicit
// watcher handoff policy for the orchestrator's subagent lifecycle boundary.
func SubagentFinish() *gollama.Tool {
	return &gollama.Tool{
		Name: "finish",
		Description: "Call when your assigned work is complete. Provide a concise report of what was done " +
			"and how it was verified. This ends your run and returns the report to whoever is waiting on " +
			"you (the user, or the coordinator that spawned you). Any background jobs you own are stopped and joined " +
			"before your result is returned. To intentionally continue a watcher, explicitly list it in handoff_jobs " +
			"with its purpose; ownership and exactly-once completion delivery transfer to your parent.",
		Params: obj(map[string]any{
			"report": strProp("summary of the work performed and its outcome"),
			"handoff_jobs": map[string]any{
				"type": "array", "description": "running watchers that must intentionally continue under parent ownership; all other owned jobs are stopped and joined",
				"items": map[string]any{"type": "object", "properties": map[string]any{
					"job_id":  strProp("owned running job id"),
					"purpose": strProp("why this watcher must continue and what follow-up it supports"),
				}, "required": []string{"job_id", "purpose"}},
			},
		}, "report"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			report, _ := getString(params, "report")
			var handoffs []jobs.RetainRequest
			seen := make(map[string]bool)
			for _, raw := range getMapSlice(params, "handoff_jobs") {
				id, _ := getString(raw, "job_id")
				purpose, _ := getString(raw, "purpose")
				id, purpose = strings.TrimSpace(id), strings.TrimSpace(purpose)
				if id == "" || purpose == "" {
					return errResult("finish: every handoff_jobs entry requires non-empty job_id and purpose"), nil
				}
				if seen[id] {
					return errResult("finish: duplicate handoff job %s", id), nil
				}
				seen[id] = true
				handoffs = append(handoffs, jobs.RetainRequest{ID: id, Purpose: purpose})
			}
			return &gollama.ToolResult{Content: "session finished", Structured: &Control{Stop: true, Report: report, HandoffJobs: handoffs}}, nil
		},
	}
}

// RequestIntegration is the integrate agent's successful control tool. It ends
// the run and asks the daemon to independently re-verify and advance the base.
func RequestIntegration() *gollama.Tool {
	return &gollama.Tool{
		Name:        "request_integration",
		Description: "Call when the workstream branch is rebased onto the base branch, conflicts are resolved or the verify failure is fixed, the result is committed, and the verify command is green. This ends the run and asks the daemon to independently re-verify and integrate.",
		Params:      obj(map[string]any{"report": strProp("summary of the resolution or fix and verification performed")}, "report"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			report, _ := getString(params, "report")
			return &gollama.ToolResult{Content: "integration requested", Structured: &Control{Stop: true, Report: report}}, nil
		},
	}
}

// ReportBlocked is a control tool: it ends the agent loop and escalates a
// blocking decision to whoever spawned the agent, distinct from a normal finish.
func ReportBlocked() *gollama.Tool {
	return &gollama.Tool{
		Name: "report_blocked",
		Description: "Call INSTEAD of finish when you cannot responsibly proceed without a decision that is not " +
			"yours to make — an unresolved design choice, conflicting requirements, or a hard-to-reverse call. " +
			"State the specific decision needed and why. This ends your run and escalates to the coordinator, which " +
			"may resolve it and resume you with an answer. Do NOT use this for ordinary implementation judgement " +
			"calls you can reasonably make yourself.",
		Params: obj(map[string]any{"reason": strProp("the specific decision needed and why you cannot proceed without it")}, "reason"),
		Call: func(ctx context.Context, params any) (*gollama.ToolResult, error) {
			reason, ok := getString(params, "reason")
			if !ok {
				return errResult("report_blocked: missing 'reason' — state the specific decision needed and why"), nil
			}
			return &gollama.ToolResult{Content: "blocked; escalating", Structured: &Control{Stop: true, Blocked: true, Report: reason}}, nil
		},
	}
}
