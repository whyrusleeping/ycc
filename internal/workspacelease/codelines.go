package workspacelease

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Line attribution of shared code files. A code file one session alone
// changes is claimed whole (claims.go). Once a session writes it through a
// file tool while another live session definitely claims it, the file gets a
// line record like a line doc's (lines.go), and from then on every file-tool
// write, and every write by a shell that ran while no other session's shell
// did, is recorded as its writer's lines. A changeset takes HEAD plus only
// this session's lines (LineView with LineViewOptions.Code), but only when the
// record separates cleanly: another live session has lines there, no change
// in it is unattributed or an ended session's, and this session's lines
// neither replace nor build on another session's. Anything else is left to
// the claim rules (the file whole, and the commit refusal while another live
// session claims it). Claims are kept alongside the record: they still drive
// overlap notices, session listings and the whole-file fallback.
//
// Only provable changes become a session's lines. The claimant's difference
// from HEAD when the record starts is its lines only when its write chain
// (codeChain) accounts for it: every change to the file since it matched
// HEAD was one of that session's observed writes. A shell's change is its
// lines only when the record accounted for the file when the shell started
// (CodeShellStart). Anything else is unattributed.

// codeLock returns key's code-line mutex. It orders a code file's file-tool
// write with its line record and write chain, a shell's recording of both,
// and line views of code files, so none sees a write apart from its record.
// It is taken after a worktree lease and the shell attribution lock, and
// before mu and linesMu.
func (s *Service) codeLock(key string) *sync.Mutex {
	s.codeMu.Lock()
	defer s.codeMu.Unlock()
	if s.codeLocks == nil {
		s.codeLocks = make(map[string]*sync.Mutex)
	}
	m := s.codeLocks[key]
	if m == nil {
		m = new(sync.Mutex)
		s.codeLocks[key] = m
	}
	return m
}

// LockCodeLines takes the code-line lock of the worktree containing path
// (see codeLock) and returns its unlock, or a no-op outside a worktree.
func (s *Service) LockCodeLines(path, fallback string) func() {
	if s == nil {
		return func() {}
	}
	key, err := CanonicalContaining(path, fallback)
	if err != nil {
		return func() {}
	}
	m := s.codeLock(key)
	m.Lock()
	return m.Unlock
}

// codeChain follows one scope's writes of a code file while no other scope
// writes it: the content after its latest observed write, and whether the
// file held HEAD's content before its first one. A write that does not start
// from the chain's content (a hand edit, another scope's write, a shell that
// did not run alone) breaks it. Chains live in memory only; one lost to a
// restart leaves a later record's earlier changes unattributed.
type codeChain struct {
	scope    string
	headBlob string // the path's HEAD blob when the chain started ("" when absent)
	clean    bool   // the content before the first write was HEAD's
	last     string // contentID after the latest observed write
	broken   bool
}

// chainsLocked returns key's write chains. The caller holds key's code-line
// lock, which guards them.
func (s *Service) chainsLocked(key string) map[string]*codeChain {
	s.codeMu.Lock()
	defer s.codeMu.Unlock()
	if s.codeChains == nil {
		s.codeChains = make(map[string]map[string]*codeChain)
	}
	chains := s.codeChains[key]
	if chains == nil {
		chains = make(map[string]*codeChain)
		s.codeChains[key] = chains
	}
	return chains
}

// contentID identifies file content (exists false for a missing file).
func contentID(content []byte, exists bool) string {
	if !exists {
		return "absent"
	}
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

// RecordCodeWrite records a file-tool write of code file path by token's
// scope, from before (read before the write; beforeErr is its read error) to
// after, before the write is claimed. It extends or breaks the scope's write
// chain, and when the file is shared (it has a line record, or another live
// scope definitely claims it) records the write as the scope's lines. A new
// record attributes the file's earlier difference from HEAD to the one other
// scope with a claim when its write chain accounts for that difference, and
// otherwise leaves it unattributed, which leaves the file to the claim rules.
// Content that is not text (it holds a NUL byte), or that cannot be read, is
// not recorded. The caller holds the code-line lock.
func (s *Service) RecordCodeWrite(path, fallback string, token *Token, before []byte, beforeErr error, after []byte) {
	if s == nil || token == nil || token.scope == "" {
		return
	}
	key, rel, ok := relativeToWorktree(path, fallback)
	if !ok {
		return
	}
	readable := beforeErr == nil || errors.Is(beforeErr, fs.ErrNotExist)
	if readable && CodeText(before) && CodeText(after) {
		s.recordSharedCode(key, rel, token.scope, before, beforeErr == nil, after)
	}
	chains := s.chainsLocked(key)
	c := chains[rel]
	s.mu.Lock()
	claimed := len(s.claimsLocked(key)[rel]) > 0
	s.mu.Unlock()
	switch {
	case !claimed:
		// Nobody has written it since it was last clean or committed (or
		// its claims were lost): the chain starts again here.
		head := newHeadState(key, "HEAD", rel)
		clean := readable && (beforeErr == nil && head.blob != "" && head.same(string(before)) || beforeErr != nil && head.blob == "")
		chains[rel] = &codeChain{scope: token.scope, headBlob: head.blob, clean: clean, last: contentID(after, true), broken: !readable}
	case c == nil || c.broken || c.scope != token.scope || !readable || contentID(before, beforeErr == nil) != c.last:
		chains[rel] = &codeChain{scope: token.scope, broken: true}
	default:
		c.last = contentID(after, true)
	}
}

// recordSharedCode is RecordCodeWrite's line record (see there).
func (s *Service) recordSharedCode(key, rel, scope string, before []byte, beforeExists bool, after []byte) {
	prior := unattributedScope
	if !s.HasLines(key, rel) {
		if len(s.otherClaimants(key, rel, scope)) == 0 {
			return // not shared
		}
		if owner := s.soleClaimant(key, rel); owner != "" && owner != scope && s.Live(owner) && s.chainAccounts(key, rel, owner, before, beforeExists) {
			prior = owner
		}
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	files := s.linesLocked(key)
	head := newHeadState(key, "HEAD", rel)
	f := files[rel]
	if f == nil {
		f = newLineFile(head.blob, head.text(string(before)))
	}
	s.numberLocked(key, f, func() {
		f.foldHead(head, s.live)
		f.apply(prior, string(before))
		f.apply(scope, string(after))
	})
	if head.same(f.liveText()) {
		delete(files, rel)
	} else {
		files[rel] = f
	}
	s.saveLinesLocked(key)
}

// soleClaimant returns the one scope with a claim on rel in worktree key, ""
// when there are none or several, an overlap claim or an unattributed mark.
func (s *Service) soleClaimant(key, rel string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	set := s.claimsLocked(key)[rel]
	if len(set) != 1 {
		return ""
	}
	if _, marked := s.unattributed[key][rel]; marked {
		return ""
	}
	for scope, entry := range set {
		if !entry.overlap {
			return scope
		}
	}
	return ""
}

// chainAccounts reports whether scope's write chain of rel accounts for
// content: it is unbroken, started from HEAD's content at the same HEAD blob,
// and content is what its latest write left. The caller holds the code-line
// lock.
func (s *Service) chainAccounts(key, rel, scope string, content []byte, exists bool) bool {
	c := s.chainsLocked(key)[rel]
	return c != nil && !c.broken && c.scope == scope && c.clean && c.last == contentID(content, exists) &&
		newHeadState(key, "HEAD", rel).blob == c.headBlob
}

// otherClaimants lists the live scopes other than scope that definitely
// claim rel in worktree key.
func (s *Service) otherClaimants(key, rel, scope string) []string {
	s.mu.Lock()
	set := s.claimsLocked(key)[rel]
	var others []string
	for by, entry := range set {
		if by != scope && !entry.overlap {
			others = append(others, by)
		}
	}
	s.mu.Unlock()
	live := others[:0]
	for _, by := range others {
		if s.Live(by) {
			live = append(live, by)
		}
	}
	return live
}

// HasLines reports whether repository-relative rel in the worktree
// containing root has a line record.
func (s *Service) HasLines(root, rel string) bool {
	if s == nil {
		return false
	}
	key, err := Canonical(root)
	if err != nil {
		return false
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	return s.linesLocked(key)[rel] != nil
}

// LineRecords returns the repository-relative paths with a line record in
// the worktree containing root.
func (s *Service) LineRecords(root string) map[string]bool {
	if s == nil {
		return nil
	}
	key, err := Canonical(root)
	if err != nil {
		return nil
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	out := make(map[string]bool)
	for rel := range s.linesLocked(key) {
		out[rel] = true
	}
	return out
}

// CodeShellState is what a shell's code attribution needs from its start:
// the worktree's hunk mark, the code files whose line record accounted for
// their content (with that record and the HEAD blob it was anchored at), and
// the content of each file an unbroken write chain follows.
type CodeShellState struct {
	mark      int
	accounted map[string]recordStart
	chained   map[string]string
}

// recordStart identifies the line record a shell started from: the record
// itself, the HEAD blob it was anchored at, and how many HEAD changes it had
// folded (lineFile.Anchors).
type recordStart struct {
	f       *lineFile
	head    string
	anchors int
}

// Tracks reports whether a shell's change of rel needs CodeShellChanged: a
// write chain followed it, or its line record accounted for it, when the
// shell started.
func (c *CodeShellState) Tracks(rel string) bool {
	if c == nil {
		return false
	}
	_, chained := c.chained[rel]
	_, accounted := c.accounted[rel]
	return chained || accounted
}

// CodeShellStart captures, as a shell starts in the worktree containing root,
// which line-recorded files the record accounts for (their content is the
// record's, with nothing unattributed pending) and the content of the files
// unbroken write chains follow (chains of paths nobody claims any more are
// dropped). Only those files are read.
func (s *Service) CodeShellStart(root string) *CodeShellState {
	if s == nil {
		return nil
	}
	key, err := Canonical(root)
	if err != nil {
		return nil
	}
	lock := s.codeLock(key)
	lock.Lock()
	defer lock.Unlock()
	state := &CodeShellState{accounted: map[string]recordStart{}, chained: map[string]string{}}
	s.mu.Lock()
	claims := s.claimsLocked(key)
	claimed := make(map[string]bool, len(claims))
	for rel, set := range claims {
		claimed[rel] = len(set) > 0
	}
	s.mu.Unlock()
	chains := s.chainsLocked(key)
	for rel, c := range chains {
		if !claimed[rel] {
			delete(chains, rel)
			continue
		}
		if c.broken {
			continue
		}
		content, _, err := ReadRegularFile(filepath.Join(key, filepath.FromSlash(rel)), MaxLineFile)
		switch {
		case err == nil:
			state.chained[rel] = contentID(content, true)
		case errors.Is(err, fs.ErrNotExist):
			state.chained[rel] = contentID(nil, false)
		}
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	state.mark = s.lineSeq[key]
	for rel, f := range s.linesLocked(key) {
		if f.Broken {
			continue
		}
		content, _, err := ReadRegularFile(filepath.Join(key, filepath.FromSlash(rel)), MaxLineFile)
		if err == nil && f.liveText() == string(content) && !f.pendingUnattributed() {
			state.accounted[rel] = recordStart{f: f, head: f.Head, anchors: f.Anchors}
		}
	}
	return state
}

// pendingUnattributed reports an unattributed change still in f's content.
func (f *lineFile) pendingUnattributed() bool {
	for _, it := range f.Items {
		if it.By == unattributedScope && it.Del == "" || it.Del == unattributedScope {
			return true
		}
	}
	return f.Created != 0 && f.CreatedBy == unattributedScope
}

// CodeShellChanged attributes a shell's change of code file rel (repository
// relative) in the worktree containing root, for token's scope. alone
// reports that no other scope's shell ran meanwhile; start is the shell's
// CodeShellStart. A write chain whose content changed continues only for a
// lone shell of the chain's scope that started from the chain's content, and
// is broken otherwise. A line-recorded file the record accounted for at the
// start records a lone shell's change as the scope's lines, including the
// changes an inspection folded in as unattributed while the shell ran, as long
// as it is still that record at the same HEAD blob with no HEAD change folded
// into it meanwhile (a record dropped and started again, or re-anchored on a
// new HEAD, even one HEAD later returns from, numbers older changes anew);
// otherwise the change stays unattributed. It takes the code-line lock.
func (s *Service) CodeShellChanged(root, rel string, token *Token, start *CodeShellState, alone bool) {
	if s == nil || token == nil || token.scope == "" || start == nil {
		return
	}
	key, err := Canonical(root)
	if err != nil {
		return
	}
	lock := s.codeLock(key)
	lock.Lock()
	defer lock.Unlock()
	content, _, readErr := ReadRegularFile(filepath.Join(key, filepath.FromSlash(rel)), MaxLineFile)
	readable := readErr == nil || errors.Is(readErr, fs.ErrNotExist)
	chains := s.chainsLocked(key)
	if c := chains[rel]; c != nil && !c.broken {
		current := contentID(content, readErr == nil)
		switch {
		case readable && current == c.last:
			// Explained by the chain's own recorded writes.
		case readable && alone && c.scope == token.scope && start.chained[rel] == c.last:
			c.last = current
		default:
			c.broken = true
		}
	}
	began, accounted := start.accounted[rel]
	if !alone || !accounted || readErr != nil || !CodeText(content) {
		return
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	files := s.linesLocked(key)
	f := files[rel]
	head := newHeadState(key, "HEAD", rel)
	if f == nil || f != began.f || f.Head != began.head || f.Anchors != began.anchors || head.blob != began.head {
		return
	}
	s.numberLocked(key, f, func() {
		f.foldHead(head, s.live)
		f.claimUnattributedSince(token.scope, start.mark)
		f.apply(token.scope, string(content))
	})
	if head.same(f.liveText()) {
		delete(files, rel)
	}
	s.saveLinesLocked(key)
}

// claimUnattributedSince attributes to scope the unattributed hunks numbered
// above mark: changes an inspection folded in while scope's shell, which ran
// alone from content the record accounted for, was writing.
func (f *lineFile) claimUnattributedSince(scope string, mark int) {
	for i := range f.Items {
		it := &f.Items[i]
		if it.By == unattributedScope && it.Ins > mark {
			it.By = scope
		}
		if it.Del == unattributedScope && it.DelH > mark {
			it.Del = scope
		}
	}
	if f.CreatedBy == unattributedScope && f.Created > mark {
		f.CreatedBy = scope
	}
}

// CodeText reports content line attribution can record for a code file:
// it holds no NUL byte (binary files are claimed whole).
func CodeText(content []byte) bool {
	return bytes.IndexByte(content, 0) < 0
}

// codeSeparable reports whether scope's version of a code file (include, from
// visibility) holds only its own changes on top of HEAD: no line another
// scope inserted is in it (a live scope's line it built on, or an
// unattributed or ended scope's change riding along), every HEAD or own line
// left out was deleted by scope (not a deletion by another scope taken along,
// or an unattributed one), scope deleted no line another scope inserted (its
// change replaces or builds on that one), and another scope did not create
// the file. Changes that leave scope's version alone, such as an
// unattributed line another scope deleted again, do not count.
func (f *lineFile) codeSeparable(scope string, include []bool) bool {
	if f.Created != 0 && f.CreatedBy != scope {
		return false
	}
	for i, it := range f.Items {
		foreignIns := it.By != "" && it.By != scope
		switch {
		case include[i] && foreignIns, !include[i] && !foreignIns && it.Del != scope, foreignIns && it.Del == scope:
			return false
		}
	}
	return true
}

// ReleaseCommittedCodeClaims drops the claims on code files (isCode, by
// repository-relative path) with a line record held by scopes that have no
// line left in it, once no change in it is unattributed and its mode is
// HEAD's: their changes were committed (typically as a line version, leaving
// another session's lines), so they no longer write it. Only claims recorded
// at or before generation before are dropped (see Generation).
func (s *Service) ReleaseCommittedCodeClaims(root string, isCode func(rel string) bool, before uint64) {
	if s == nil || isCode == nil {
		return
	}
	key, err := Canonical(root)
	if err != nil {
		return
	}
	s.mu.Lock()
	byPath := s.claimsLocked(key)
	claimed := make(map[string][]string)
	for rel, set := range byPath {
		for scope, entry := range set {
			if entry.gen <= before {
				claimed[rel] = append(claimed[rel], scope)
			}
		}
	}
	s.mu.Unlock()
	lock := s.codeLock(key)
	release := make(map[string][]string)
	for rel, scopes := range claimed {
		if !isCode(rel) || !s.HasLines(key, rel) {
			continue
		}
		lock.Lock()
		settled := s.settledLocked(key, rel)
		lock.Unlock()
		if settled == nil {
			continue
		}
		for _, scope := range scopes {
			if !settled[scope] {
				release[scope] = append(release[scope], rel)
			}
		}
	}
	if len(release) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for scope, paths := range release {
		for _, rel := range paths {
			set := byPath[rel]
			if entry, ok := set[scope]; ok && entry.gen <= before {
				delete(set, scope)
				changed = true
			}
			if set != nil && len(set) == 0 {
				delete(byPath, rel)
			}
		}
	}
	if changed {
		s.saveLocked(key)
	}
}

// settledLocked folds rel's record onto HEAD and the current content and
// returns the scopes with a line in it, or nil when a change there is
// unattributed, the file's executable bit differs from HEAD's (a mode change
// the record cannot hold), or it cannot be read. The caller holds the
// code-line lock.
func (s *Service) settledLocked(key, rel string) map[string]bool {
	current, mode, err := ReadRegularFile(filepath.Join(key, filepath.FromSlash(rel)), MaxLineFile)
	if err != nil || !CodeText(current) {
		return nil
	}
	commit, unborn, err := currentHead(key)
	if err != nil || unborn {
		return nil
	}
	out, err := exec.Command("git", "-C", key, "--literal-pathspecs", "ls-tree", "--full-tree", commit, "--", rel).Output()
	if err != nil || (strings.HasPrefix(string(out), "100755 ") != (mode&0o111 != 0)) {
		return nil
	}
	s.linesMu.Lock()
	defer s.linesMu.Unlock()
	files := s.linesLocked(key)
	f := files[rel]
	if f == nil {
		return nil
	}
	before := f.snapshot()
	s.numberLocked(key, f, func() {
		f.foldHead(newHeadState(key, "HEAD", rel), s.live)
		f.apply(unattributedScope, string(current))
	})
	if f.snapshot() != before {
		s.saveLinesLocked(key)
	}
	scopes := map[string]bool{}
	for _, it := range f.Items {
		for _, by := range []string{it.By, it.Del} {
			if by == unattributedScope {
				return nil
			}
			if by != "" {
				scopes[by] = true
			}
		}
	}
	return scopes
}
