package workspacelease

import (
	"os"
	"sort"
)

// ShellRun is one running shell command of a scope in a canonical worktree,
// registered so that shell write attribution can tell whether another scope's
// shell ran at the same time (internal/tools/shellclaims.go).
type ShellRun struct {
	key, scope string
	background bool
	others     map[*ShellRun]bool // other scopes' runs in key that overlapped this one
	// started is set by ShellStarted once the run's first snapshot is taken
	// (its command runs only after that); start is that snapshot's dirty set
	// without bookkeeping paths, nil when unknown; seq orders the starts of
	// runs; gen is the claim generation the snapshot began at.
	started bool
	start   map[string]PathStamp
	seq     uint64
	gen     uint64
}

// PathStamp identifies one state of a dirty path for shell attribution: a
// change of any field is a write.
type PathStamp struct {
	Exists bool
	Size   int64
	Mtime  int64 // UnixNano
	Mode   os.FileMode
}

// BeginShell registers a shell command of token's scope in canonical worktree
// key; background marks a background job. Call it before the command's first
// snapshot, ShellStarted after it, and EndShell after its last one. It returns
// nil for an unscoped command. Foreground commands overlap each other, and a
// background job overlaps every other scope's shell when it ends; a foreground
// command counts another scope's background job only once the job has
// changed the worktree (see EndShell).
func (s *Service) BeginShell(key string, token *Token, background bool) *ShellRun {
	if s == nil || key == "" || token.Scope() == "" {
		return nil
	}
	scope := token.Scope()
	run := &ShellRun{key: key, scope: scope, background: background, others: map[*ShellRun]bool{}}
	s.mu.Lock()
	defer s.mu.Unlock()
	for other := range s.shells {
		if other.key == key && other.scope != scope {
			other.others[run] = true
			run.others[other] = true
		}
	}
	s.shells[run] = struct{}{}
	return run
}

// ShellStarted records run's starting dirty set (repository-relative paths
// with their stamps, bookkeeping paths left out; nil when unknown) and the
// claim generation its snapshot began at. Call it once the first snapshot is
// taken and before the command runs. A run never started has not run its
// command yet; one started with a nil set (an oversized dirty set, or a job
// recovered after a daemon restart) is assumed to write.
func (s *Service) ShellStarted(run *ShellRun, entries map[string]PathStamp, gen uint64) {
	if s == nil || run == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shellSeq++
	run.started, run.start, run.seq, run.gen = true, entries, s.shellSeq, gen
}

// ShellOverlap names, each sorted, the other scopes whose shells, foreground
// or background, ran in a run's worktree while it was registered (Ran), and
// those of them whose overlapping runs include a background job (Jobs).
// Alone reports that no other scope's shell was registered there at any time
// while the run was, not even a background job EndShell leaves out of Ran:
// the strict test line attribution of code files needs (codelines.go).
type ShellOverlap struct {
	Ran   []string
	Jobs  []string
	Alone bool
}

// AttributeShell runs fn, which ends a shell's registration (EndShell) and
// records its claims, while no other shell's attribution runs, so a shell
// ending meanwhile sees either the run still registered or its claims.
func (s *Service) AttributeShell(fn func()) {
	if s == nil {
		fn()
		return
	}
	s.attrMu.Lock()
	defer s.attrMu.Unlock()
	fn()
}

// EndShell unregisters run and reports the other scopes whose shells ran in
// its worktree at any time while it was registered. For a foreground run,
// another scope's background job counts only when it may have written: when
// its starting dirty set is unknown, or when a path changed after the job
// started and before this run did that no claim or unattributed mark recorded
// since the job started accounts for (jobWroteLocked). A job that only reads
// (a remote ssh, a soak timer, a monitor) therefore leaves the foreground
// command's writes to it. Call it within AttributeShell.
func (s *Service) EndShell(run *ShellRun) ShellOverlap {
	if s == nil || run == nil {
		return ShellOverlap{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.shells, run)
	alone := len(run.others) == 0
	ran, jobs := map[string]bool{}, map[string]bool{}
	for other := range run.others {
		if !run.background && other.background && !s.jobWroteLocked(other, run) {
			continue
		}
		ran[other.scope] = true
		if other.background {
			jobs[other.scope] = true
		}
	}
	// Runs still registered keep their reference to run (they need its scope);
	// run's own references are no longer needed, so a long job does not pin
	// the earlier commands it overlapped.
	run.others = nil
	return ShellOverlap{Ran: sortedKeys(ran), Jobs: sortedKeys(jobs), Alone: alone}
}

// jobWroteLocked reports whether background job may have written in the
// worktree before foreground run started, as far as their starting dirty
// sets show. A job whose command has not started yet, or that started after
// run did, has shown no write (a write landing in run's own window goes to
// run: the narrower window wins). Unknown starting sets count as a write. A
// path whose state differs from the job's start is accounted for by a claim
// or unattributed mark recorded since (a file-tool write, an attributed
// shell write, any scope's); otherwise, a hand edit included, the job may
// have made it. Paths that left the dirty set (committed or reverted) do not
// count. Callers hold s.mu.
func (s *Service) jobWroteLocked(job, run *ShellRun) bool {
	switch {
	case !job.started:
		return false
	case job.start == nil || !run.started || run.start == nil:
		return true
	case job.seq > run.seq:
		return false
	}
	byPath := s.claimsLocked(job.key)
	marks := s.unattributed[job.key]
	for rel, stamp := range run.start {
		if prior, ok := job.start[rel]; ok && prior == stamp {
			continue
		}
		explained := marks[rel] > job.gen
		for _, claim := range byPath[rel] {
			explained = explained || claim.gen > job.gen
		}
		if !explained {
			return true
		}
	}
	return false
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}
