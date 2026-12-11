// Package server implements the daemon's Connect-RPC surface: start
// sessions, list them, subscribe to a session's event stream (with replay from
// an offset), and send input. A bearer-token interceptor guards every RPC.
package server

import (
	"context"
	"crypto/cipher"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	"google.golang.org/protobuf/proto"

	"github.com/whyrusleeping/ycc/internal/config"
	"github.com/whyrusleeping/ycc/internal/credenv"
	"github.com/whyrusleeping/ycc/internal/docs"
	"github.com/whyrusleeping/ycc/internal/engine"
	"github.com/whyrusleeping/ycc/internal/event"
	"github.com/whyrusleeping/ycc/internal/health"
	"github.com/whyrusleeping/ycc/internal/hostperf"
	"github.com/whyrusleeping/ycc/internal/imagefit"
	"github.com/whyrusleeping/ycc/internal/jobs"
	"github.com/whyrusleeping/ycc/internal/orchestrator"
	"github.com/whyrusleeping/ycc/internal/session"
	"github.com/whyrusleeping/ycc/internal/sessionview"
	"github.com/whyrusleeping/ycc/internal/subusage"
	"github.com/whyrusleeping/ycc/internal/uianalytics"
	"github.com/whyrusleeping/ycc/internal/upload"
	"github.com/whyrusleeping/ycc/internal/usage"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
	"github.com/whyrusleeping/ycc/proto/ycc/v1/yccv1connect"
)

// Server adapts a session.Manager to the generated SessionServiceHandler.
type Server struct {
	yccv1connect.UnimplementedSessionServiceHandler
	mgr        *session.Manager
	subUsage   *subusage.Service
	viewMu     sync.Mutex
	viewStores map[string]*sessionview.Store
	searchMu   sync.Mutex
	searches   map[string]*projectSearch // by root workspace
	// viewKeepalive is how long a SubscribeSessionView stream may stay silent
	// before an empty SessionViewUpdate is sent (see sessionViewKeepalive).
	viewKeepalive   time.Duration
	anthropicLogin  anthropicLoginState
	openaiLogin     openaiLoginState
	googleLogin     googleLoginState
	analytics       *uianalytics.Store // nil: usage events are validated and discarded
	health          *health.Monitor    // nil: GetHealth reports no checks
	hostPerformance *hostperf.History
	uploads         *upload.Store
	videoCipher     cipher.AEAD
}

// sessionViewKeepalive bounds silence on SubscribeSessionView. Quiet sessions
// (idle, waiting on a question) otherwise send nothing, and mobile clients'
// transport idle timers (iOS URLSession's per-task inactivity timeout, proxy /
// NAT idle reaping on tunnelled links) then kill the stream, forcing a
// reconnect plus a full snapshot re-download. An update with neither state nor
// transient event is a no-op for clients.
const sessionViewKeepalive = 20 * time.Second

// New returns a Server backed by mgr. It reports subscription usage from the
// registry's shared usage service when one is set.
func New(mgr *session.Manager) *Server {
	var usage *subusage.Service
	if mgr != nil {
		usage = mgr.SubscriptionUsage()
	}
	if usage == nil {
		usage = subusage.NewService(nil)
	}
	return &Server{mgr: mgr, subUsage: usage, viewStores: make(map[string]*sessionview.Store), viewKeepalive: sessionViewKeepalive, uploads: upload.New(), videoCipher: newVideoCipher()}
}

// ListModes returns the selectable session modes, the default one, and the
// opening-prompt presets with where clients offer each.
func (s *Server) ListModes(_ context.Context, _ *connect.Request[v1.ListModesRequest]) (*connect.Response[v1.ListModesResponse], error) {
	var modes []*v1.Mode
	for _, m := range orchestrator.Modes() {
		modes = append(modes, &v1.Mode{Name: m.Name, Title: m.Title, Description: m.Description})
	}
	var presets []*v1.Preset
	for _, p := range orchestrator.Presets() {
		presets = append(presets, &v1.Preset{Name: p.Name, Title: p.Title, Description: p.Description, Mode: p.Mode, OpeningPrompt: p.Prompt, Placement: p.Placement})
	}
	return connect.NewResponse(&v1.ListModesResponse{Modes: modes, Presets: presets, DefaultMode: orchestrator.DefaultMode}), nil
}

// Preserve the difference between no override and an explicitly empty allowlist,
// even when protobuf decodes the latter with a nil names slice.
func subagentModels(allow *v1.SubagentModelAllowlist) []string {
	if allow == nil {
		return nil
	}
	return append([]string{}, allow.Names...)
}

// StartSession creates and launches a new session.
func (s *Server) StartSession(_ context.Context, req *connect.Request[v1.StartSessionRequest]) (*connect.Response[v1.StartSessionResponse], error) {
	m := req.Msg
	// Opening-prompt attachments follow exactly the SendInput rules, and are
	// validated BEFORE Start so a bad picture never leaves a stray session log.
	images, err := checkInputImages(m.Images)
	if err != nil {
		return nil, err
	}
	sess, err := s.mgr.Start(session.Config{
		Workspace:           m.Workspace,
		Origin:              session.OriginUser,
		Mode:                m.Mode,
		Prompt:              m.Prompt,
		Project:             m.Project,
		CoordinatorModel:    m.CoordinatorModel,
		CoordinatorThinking: m.CoordinatorThinking,
		SubagentModels:      subagentModels(m.SubagentModels),
		Preset:              m.Preset,
		Images:              images,
		PlanOnly:            m.PlanOnly,
	})
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) || errors.Is(err, session.ErrUnknownModel) || errors.Is(err, session.ErrPlanOnlyMode) || errors.Is(err, session.ErrUnknownThinkingLevel) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if errors.Is(err, session.ErrDisabledModel) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.StartSessionResponse{SessionId: sess.ID}), nil
}

// ListProjects returns the registered projects (name + path) for the picker,
// most-recently-used first (approximate; see Manager.ProjectsByRecency).
// Each project's local git status and onboarding check shell out / hit disk,
// so they run concurrently (bounded) rather than serially: clients call this
// on every return to their home screen.
func (s *Server) ListProjects(_ context.Context, _ *connect.Request[v1.ListProjectsRequest]) (*connect.Response[v1.ListProjectsResponse], error) {
	projects := s.mgr.ProjectsByRecency()
	projs := make([]*v1.ProjectInfo, len(projects))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, p := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			projs[i] = s.projectInfo(p.Name, p.Path)
		}()
	}
	wg.Wait()
	return connect.NewResponse(&v1.ListProjectsResponse{Projects: projs}), nil
}

func (s *Server) projectInfo(name, path string) *v1.ProjectInfo {
	info := &v1.ProjectInfo{
		Name: name, Path: path,
		NeedsOnboarding:     proto.Bool(docs.NeedsOnboarding(path)),
		SessionCoordination: docs.SessionCoordination(path),
	}
	if status := s.mgr.ProjectGitStatus(path); status != nil {
		info.Git = &v1.GitStatus{
			Branch: status.Branch, HasUpstream: status.HasUpstream,
			Ahead: int32(status.Ahead), Behind: int32(status.Behind), Dirty: status.Dirty,
			LastFetchUnix: status.LastFetch.Unix(), FetchError: status.FetchError,
		}
		if status.LastFetch.IsZero() {
			info.Git.LastFetchUnix = 0
		}
	}
	return info
}

// RemoveProject deregisters a project by name.
func (s *Server) RemoveProject(_ context.Context, req *connect.Request[v1.RemoveProjectRequest]) (*connect.Response[v1.RemoveProjectResponse], error) {
	if err := s.mgr.RemoveProject(req.Msg.Name); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.RemoveProjectResponse{}), nil
}

// RenameProject renames a registered project. Unknown names map to
// not_found and collisions to already_exists so clients can present precise
// errors instead of a generic failure.
func (s *Server) RenameProject(_ context.Context, req *connect.Request[v1.RenameProjectRequest]) (*connect.Response[v1.RenameProjectResponse], error) {
	p, err := s.mgr.RenameProject(req.Msg.Name, req.Msg.NewName)
	if err != nil {
		code := connect.CodeInternal
		switch {
		case strings.Contains(err.Error(), "unknown project"):
			code = connect.CodeNotFound
		case strings.Contains(err.Error(), "already in use"):
			code = connect.CodeAlreadyExists
		case strings.Contains(err.Error(), "must not be empty"):
			code = connect.CodeInvalidArgument
		}
		return nil, connect.NewError(code, err)
	}
	return connect.NewResponse(&v1.RenameProjectResponse{Project: &v1.ProjectInfo{
		Name: p.Name, Path: p.Path,
		NeedsOnboarding:     proto.Bool(docs.NeedsOnboarding(p.Path)),
		SessionCoordination: docs.SessionCoordination(p.Path),
	}}), nil
}

// SetProjectSettings changes per-project settings in the project's
// .ycc/config.toml and returns the updated project.
func (s *Server) SetProjectSettings(_ context.Context, req *connect.Request[v1.SetProjectSettingsRequest]) (*connect.Response[v1.SetProjectSettingsResponse], error) {
	if strings.TrimSpace(req.Msg.Project) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("project is required"))
	}
	if req.Msg.SessionCoordination != nil {
		if err := s.mgr.SetSessionCoordination(req.Msg.Project, req.Msg.GetSessionCoordination()); err != nil {
			if errors.Is(err, session.ErrUnknownProject) {
				return nil, connect.NewError(connect.CodeNotFound, err)
			}
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	for _, p := range s.mgr.Projects() {
		if p.Name == req.Msg.Project {
			return connect.NewResponse(&v1.SetProjectSettingsResponse{Project: s.projectInfo(p.Name, p.Path)}), nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("%w %q", session.ErrUnknownProject, req.Msg.Project))
}

// ListProjectNotices returns a project's notice board: active notices, live
// sessions' intents and the live sessions themselves. While session
// coordination is off only the sessions holding leases are listed.
func (s *Server) ListProjectNotices(_ context.Context, req *connect.Request[v1.ListProjectNoticesRequest]) (*connect.Response[v1.ListProjectNoticesResponse], error) {
	notices, intents, err := s.mgr.ProjectNoticeBoard(req.Msg.Project)
	var sessions []session.LiveSession
	if err == nil {
		sessions, err = s.mgr.ProjectLiveSessions(req.Msg.Project)
	}
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	resp := &v1.ListProjectNoticesResponse{}
	for _, n := range notices {
		resp.Notices = append(resp.Notices, projectNoticeProto(n))
	}
	for _, in := range intents {
		resp.Intents = append(resp.Intents, &v1.SessionIntent{SessionId: in.SessionID, Text: in.Text, SetAt: in.SetAt.UTC().Format(time.RFC3339)})
	}
	for _, ls := range sessions {
		p := &v1.ProjectLiveSession{
			SessionId: ls.ID, Mode: ls.Mode, Activity: ls.Activity, LastActivity: rfc3339OrEmpty(ls.LastActivity),
			FocusTasks: ls.Focus, Held: ls.Held, Title: ls.Title, Intent: ls.Intent, RunningJobs: int32(len(ls.Jobs)),
		}
		if ls.Intent != "" {
			p.IntentSetAt = rfc3339OrEmpty(ls.IntentAt)
		}
		if !ls.InPrimary {
			p.Worktree = ls.Workspace
		}
		p.Claims = claimedPathsProto(ls.Claims)
		for _, l := range ls.Leases {
			p.Leases = append(p.Leases, &v1.SessionLease{Name: l.Name, Reason: l.Reason, AcquiredAt: rfc3339OrEmpty(l.AcquiredAt),
				ExpiresAt: rfc3339OrEmpty(l.ExpiresAt), JobId: l.JobID})
		}
		resp.Sessions = append(resp.Sessions, p)
	}
	return connect.NewResponse(resp), nil
}

// claimedPathsProto maps a live session's claims, in order. Claims are never
// ambiguous any more (a path two sessions' shells may have written is left
// unattributed, unclaimed), so the deprecated ClaimedPath.ambiguous stays false.
func claimedPathsProto(claims []session.PathClaim) []*v1.ClaimedPath {
	var out []*v1.ClaimedPath
	for _, c := range claims {
		out = append(out, &v1.ClaimedPath{Path: c.Path, Since: rfc3339OrEmpty(c.Since)})
	}
	return out
}

func projectNoticeProto(n session.Notice) *v1.ProjectNotice {
	return &v1.ProjectNotice{
		Id: n.ID, Text: n.Text, Subject: n.Subject, SessionId: n.SessionID, Actor: n.Actor, TaskIds: n.Tasks,
		PostedAt: n.PostedAt.UTC().Format(time.RFC3339), ExpiresAt: n.ExpiresAt.UTC().Format(time.RFC3339),
	}
}

func rfc3339OrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// PostProjectNotice posts a notice to the project's board as the user.
func (s *Server) PostProjectNotice(_ context.Context, req *connect.Request[v1.PostProjectNoticeRequest]) (*connect.Response[v1.PostProjectNoticeResponse], error) {
	// Bound the seconds before converting, so a huge value cannot wrap into
	// an accepted duration; the board checks the exact bounds.
	secs := req.Msg.ExpiresInSeconds
	if secs < 0 || secs > int64(24*time.Hour/time.Second) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("expires_in_seconds %d is outside 60 to 86400", secs))
	}
	n, err := s.mgr.PostProjectNotice(req.Msg.Project, req.Msg.Text, req.Msg.Subject, time.Duration(secs)*time.Second)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeNotFound, err)
		case errors.Is(err, orchestrator.ErrCoordinationDisabled):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.PostProjectNoticeResponse{Notice: projectNoticeProto(n)}), nil
}

// ClearProjectNotice clears an active notice on the user's behalf.
func (s *Server) ClearProjectNotice(_ context.Context, req *connect.Request[v1.ClearProjectNoticeRequest]) (*connect.Response[v1.ClearProjectNoticeResponse], error) {
	if strings.TrimSpace(req.Msg.Id) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("id is required"))
	}
	if err := s.mgr.ClearProjectNotice(req.Msg.Project, req.Msg.Id, req.Msg.Reason); err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject), errors.Is(err, session.ErrUnknownNotice):
			return nil, connect.NewError(connect.CodeNotFound, err)
		case errors.Is(err, orchestrator.ErrCoordinationDisabled):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.ClearProjectNoticeResponse{}), nil
}

// ListSessions returns all live sessions and their current status, optionally
// filtered to a single project.
func (s *Server) ListSessions(_ context.Context, req *connect.Request[v1.ListSessionsRequest]) (*connect.Response[v1.ListSessionsResponse], error) {
	var infos []*v1.SessionInfo
	for _, sess := range s.mgr.ListByProject(req.Msg.Project) {
		status, awaiting := sess.StatusWithJobContinuation()
		infos = append(infos, &v1.SessionInfo{
			SessionId:    sess.ID,
			Mode:         sess.Mode,
			Status:       string(status),
			Workspace:    sess.Workspace,
			AwaitingJobs: awaiting,
		})
	}
	return connect.NewResponse(&v1.ListSessionsResponse{Sessions: infos}), nil
}

// ListSessionHistory enumerates all sessions for a project (live + persisted
// on-disk logs), most-recent first. Unlike ListSessions it includes
// sessions that are no longer live in memory.
func (s *Server) ListSessionHistory(_ context.Context, req *connect.Request[v1.ListSessionHistoryRequest]) (*connect.Response[v1.ListSessionHistoryResponse], error) {
	sums, pinned, next, err := s.mgr.ListSessionHistoryPagePinning(req.Msg.Project, int(req.Msg.Limit), req.Msg.Cursor,
		session.HistoryPins{ToRevisit: req.Msg.PinToRevisit})
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) || errors.Is(err, session.ErrInvalidHistoryCursor) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.ListSessionHistoryResponse{
		Sessions: sessionSummariesProto(sums), Pinned: sessionSummariesProto(pinned), NextCursor: next,
	}), nil
}

// homePageLimit is ListHomeSessions' default per-project first-page size.
const homePageLimit = 50

// ListHomeSessions answers a home screen's whole refresh in one round trip:
// the registered projects plus each distinct workspace's first history page
// and work-loop session ids. A project whose history fails reports its error
// in its own page instead of failing the request.
func (s *Server) ListHomeSessions(_ context.Context, req *connect.Request[v1.ListHomeSessionsRequest]) (*connect.Response[v1.ListHomeSessionsResponse], error) {
	limit := int(req.Msg.Limit)
	if limit <= 0 {
		limit = homePageLimit
	}
	projects := s.mgr.ProjectsByRecency()
	// Aliases of one workspace would list the same logs; keep the first name.
	seen := make(map[string]bool, len(projects))
	var names []string
	for _, p := range projects {
		key := filepath.Clean(p.Path)
		if seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, p.Name)
	}
	infos := make([]*v1.ProjectInfo, len(projects))
	pages := make([]*v1.ProjectSessionPage, len(names))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, p := range projects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			infos[i] = s.projectInfo(p.Name, p.Path)
		}()
	}
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			pages[i] = s.homePage(name, limit, req.Msg.PinNeedsYou)
		}()
	}
	wg.Wait()
	return connect.NewResponse(&v1.ListHomeSessionsResponse{Projects: infos, Pages: pages}), nil
}

// homePage is one project's ListHomeSessions page.
func (s *Server) homePage(name string, limit int, pinNeedsYou bool) *v1.ProjectSessionPage {
	page := &v1.ProjectSessionPage{Project: name}
	sums, pinned, next, err := s.mgr.ListSessionHistoryPagePinning(name, limit, "",
		session.HistoryPins{ToRevisit: pinNeedsYou, Waiting: pinNeedsYou})
	if err != nil {
		page.Error = err.Error()
		return page
	}
	page.Sessions = sessionSummariesProto(sums)
	page.Pinned = sessionSummariesProto(pinned)
	page.NextCursor = next
	// Loop badges are supplemental: a failure leaves them off.
	if wl, err := s.mgr.GetWorkLoop(name); err != nil {
		log.Printf("ycc: home sessions: work loop for %q: %v", name, err)
	} else if wl != nil {
		seenIDs := map[string]bool{}
		add := func(id string) {
			if id = strings.TrimSpace(id); id != "" && !seenIDs[id] {
				seenIDs[id] = true
				page.LoopSessionIds = append(page.LoopSessionIds, id)
			}
		}
		for _, sn := range wl.Sessions {
			add(sn.SessionID)
		}
		// Every slot's live session, working or waiting (parallel loops).
		for _, slot := range wl.Slots {
			add(slot.SessionID)
		}
		add(wl.CurrentSessionID)
	}
	return page
}

func sessionSummariesProto(rows []session.SessionSummary) []*v1.SessionSummary {
	out := make([]*v1.SessionSummary, 0, len(rows))
	for _, row := range rows {
		out = append(out, sessionSummaryProto(row))
	}
	return out
}

func sessionSummaryProto(su session.SessionSummary) *v1.SessionSummary {
	preview := ""
	if su.ToRevisit {
		preview = su.ReplyPreview
	}
	models := make([]*v1.SessionModelUsage, 0, len(su.ModelUsage))
	for _, usage := range su.ModelUsage {
		models = append(models, &v1.SessionModelUsage{Model: usage.Model, Tokens: usage.Tokens})
	}
	return &v1.SessionSummary{
		SessionId:         su.ID,
		Origin:            su.Origin,
		HumanParticipated: su.HumanParticipated,
		HumanFollowUp:     su.HumanFollowUp,
		Mode:              su.Mode,
		Status:            string(su.Status),
		Workspace:         su.Workspace,
		Title:             su.Title,
		StartedAt:         rfc3339(su.StartedAt),
		LastActivity:      rfc3339(su.LastActivity),
		FocusTasks:        su.FocusTasks,
		Turns:             int64(su.Turns),
		ToolCalls:         int64(su.ToolCalls),
		Live:              su.Live,
		WaitingInput:      su.Waiting,
		ModelUsage:        models,
		TotalTokens:       su.TotalTokens,
		ContextTokens:     su.ContextTokens,
		AwaitingJobs:      su.AwaitingJobs,
		FollowUp:          su.FollowUp,
		FollowUpAt:        rfc3339(su.FollowUpAt),
		ReadThrough:       rfc3339(su.ReadThrough),
		WorkstreamId:      su.WorkstreamID,
		ForkedFrom:        su.ForkedFrom,
		ToRevisit:         su.ToRevisit,
		TurnEndedAt:       rfc3339Nano(su.TurnEndedAt),
		TurnEndSeq:        int64(su.TurnEndSeq),
		ReplyPreview:      preview,
	}
}

func (s *Server) SetSessionFollowUp(_ context.Context, req *connect.Request[v1.SetSessionFollowUpRequest]) (*connect.Response[v1.SetSessionFollowUpResponse], error) {
	at, err := s.mgr.SetSessionFollowUp(req.Msg.Project, req.Msg.SessionId, req.Msg.FollowUp)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.SetSessionFollowUpResponse{FollowUp: req.Msg.FollowUp, FollowUpAt: rfc3339(at)}), nil
}

func quickRepliesProto(replies []session.QuickReply) []*v1.QuickReply {
	out := make([]*v1.QuickReply, 0, len(replies))
	for _, r := range replies {
		out = append(out, &v1.QuickReply{Id: r.ID, Label: r.Label, Text: r.Text, Icon: r.Icon})
	}
	return out
}

func (s *Server) GetQuickReplies(_ context.Context, req *connect.Request[v1.GetQuickRepliesRequest]) (*connect.Response[v1.GetQuickRepliesResponse], error) {
	global, err := s.mgr.GlobalQuickReplies()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	replies, err := s.mgr.QuickReplies(req.Msg.Project)
	// An empty project with no single default (e.g. the Settings editor)
	// still gets the daemon-wide list.
	if err != nil && !(req.Msg.Project == "" && errors.Is(err, session.ErrUnknownProject)) {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.GetQuickRepliesResponse{
		Global:  quickRepliesProto(global),
		Project: quickRepliesProto(replies),
	}), nil
}

func (s *Server) SetQuickReplies(_ context.Context, req *connect.Request[v1.SetQuickRepliesRequest]) (*connect.Response[v1.SetQuickRepliesResponse], error) {
	in := make([]session.QuickReply, 0, len(req.Msg.Replies))
	for _, r := range req.Msg.Replies {
		in = append(in, session.QuickReply{ID: r.GetId(), Label: r.GetLabel(), Text: r.GetText(), Icon: r.GetIcon()})
	}
	var stored []session.QuickReply
	var err error
	if req.Msg.Global {
		stored, err = s.mgr.SetGlobalQuickReplies(in)
	} else {
		stored, err = s.mgr.SetQuickReplies(req.Msg.Project, in)
	}
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) || errors.Is(err, session.ErrInvalidQuickReplies) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.SetQuickRepliesResponse{Replies: quickRepliesProto(stored)}), nil
}

// MarkSessionsRead advances the user's shared read marks. Unparseable stamps
// are rejected; unknown sessions are skipped by the manager.
func (s *Server) MarkSessionsRead(_ context.Context, req *connect.Request[v1.MarkSessionsReadRequest]) (*connect.Response[v1.MarkSessionsReadResponse], error) {
	marks := make([]session.SessionReadMark, 0, len(req.Msg.Marks))
	for _, mark := range req.Msg.Marks {
		t, err := time.Parse(time.RFC3339Nano, mark.ReadThrough)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("read_through for %q: %w", mark.SessionId, err))
		}
		marks = append(marks, session.SessionReadMark{SessionID: mark.SessionId, ReadThrough: t})
	}
	got, err := s.mgr.MarkSessionsRead(req.Msg.Project, marks)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := make([]*v1.SessionReadMark, 0, len(got))
	for _, mark := range got {
		out = append(out, &v1.SessionReadMark{SessionId: mark.SessionID, ReadThrough: rfc3339(mark.ReadThrough)})
	}
	return connect.NewResponse(&v1.MarkSessionsReadResponse{Marks: out}), nil
}

// MarkSessionDone settles a To revisit session, or restores an earlier mark.
func (s *Server) MarkSessionDone(_ context.Context, req *connect.Request[v1.MarkSessionDoneRequest]) (*connect.Response[v1.MarkSessionDoneResponse], error) {
	var through time.Time
	if req.Msg.DoneThrough != "" || !req.Msg.Restore {
		t, err := time.Parse(time.RFC3339Nano, req.Msg.DoneThrough)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("done_through: %w", err))
		}
		through = t
	}
	got, err := s.mgr.MarkSessionDone(req.Msg.Project, req.Msg.SessionId, through, req.Msg.Restore)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.MarkSessionDoneResponse{
		PreviousDoneThrough: rfc3339Nano(got.Previous),
		DoneThrough:         rfc3339Nano(got.Current),
	}), nil
}

// rfc3339Nano keeps full precision for stamps that are compared exactly
// (done marks), unlike the millisecond list timestamps.
func rfc3339Nano(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// GetSessionTranscript returns a session's full event log (live or persisted on
// disk) so the session browser can render a read-only replayed transcript with
// the same event components as the live view.
func (s *Server) GetSessionTranscript(_ context.Context, req *connect.Request[v1.GetSessionTranscriptRequest]) (*connect.Response[v1.GetSessionTranscriptResponse], error) {
	evs, err := s.mgr.SessionTranscript(req.Msg.Project, req.Msg.SessionId)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	out := make([]*v1.Event, 0, len(evs))
	for _, ev := range evs {
		out = append(out, transcriptEventToProto(ev, req.Msg.OmitProviderState))
	}
	return connect.NewResponse(&v1.GetSessionTranscriptResponse{Events: out}), nil
}

func (s *Server) sessionViewStore(project, id string) (*sessionview.Store, string, int64, int64, error) {
	workspace, logPath, durableSeq, durableOffset, err := s.mgr.SessionViewLogPath(project, id)
	if err != nil {
		return nil, "", 0, 0, err
	}
	s.viewMu.Lock()
	defer s.viewMu.Unlock()
	store := s.viewStores[workspace]
	if store == nil {
		store, err = sessionview.Open(filepath.Join(workspace, ".ycc", "session-view.sqlite"))
		if err != nil {
			return nil, "", 0, 0, err
		}
		s.viewStores[workspace] = store
	}
	return store, logPath, durableSeq, durableOffset, nil
}

func sessionViewError(err error) error {
	switch {
	case errors.Is(err, session.ErrUnknownProject):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, session.ErrUnknownSession), errors.Is(err, sql.ErrNoRows), errors.Is(err, os.ErrNotExist):
		return connect.NewError(connect.CodeNotFound, err)
	default:
		return connect.NewError(connect.CodeInternal, err)
	}
}

func presentationState(st sessionview.State) *v1.SessionViewState {
	out := &v1.SessionViewState{IndexedThroughSeq: st.IndexedThrough, LastEventTimestamp: truncatePresentationString(st.LastTimestamp, 128),
		Phase: st.Phase, ErrorMessage: truncatePresentationString(st.ErrorMessage, 2048), ErrorRetryable: st.ErrorRetryable,
		CoordinatorModel: truncatePresentationString(st.Coordinator, 256), ContextTokens: st.ContextTokens, HasContextTokens: st.HasContext,
		RolloverAvailable: st.Rollover, PendingRowId: truncatePresentationString(st.PendingRowID, 256), PauseRequested: st.PauseRequested,
		AwaitingJobs: st.Phase == "idle" && st.AwaitingJobs, IndexGeneration: st.Generation, PlanOnly: st.PlanOnly,
		PendingQuestionSeq: sessionview.QuestionSeq(st.PendingRowID)}
	for _, task := range st.FocusTasks {
		if len(out.FocusTasks) == 32 {
			break
		}
		out.FocusTasks = append(out.FocusTasks, truncatePresentationString(task, 64))
	}
	pending := st.Pending
	if len(pending) > 8 {
		out.PendingQuestionsTruncated = true
		pending = pending[:8]
	}
	for _, q := range pending {
		options := q.Options
		if len(options) > 8 {
			out.PendingQuestionsTruncated = true
			options = options[:8]
		}
		bounded := make([]string, len(options))
		for i, option := range options {
			if len(option) > 128 {
				out.PendingQuestionsTruncated = true
			}
			bounded[i] = truncatePresentationString(option, 128)
		}
		if len(q.Prompt) > 256 {
			out.PendingQuestionsTruncated = true
		}
		out.PendingQuestions = append(out.PendingQuestions, &v1.SessionViewQuestion{Prompt: truncatePresentationString(q.Prompt, 256), Options: bounded})
	}
	return out
}

func truncatePresentationString(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	for limit > 0 && value[limit]&0xc0 == 0x80 {
		limit--
	}
	return value[:limit] + "…"
}

func presentationRow(r sessionview.Row) *v1.SessionPresentationRow {
	out := &v1.SessionPresentationRow{Id: r.ID, PositionSeq: r.PositionSeq, UpdatedSeq: r.UpdatedSeq, HasDetail: r.HasDetail}
	for _, ev := range r.Events {
		out.Events = append(out.Events, transcriptEventToProto(ev, true))
	}
	return out
}

func trimSessionViewResponse(out *v1.GetSessionViewResponse, requestedBytes int) {
	budget := sessionview.ByteLimit(requestedBytes)
	for proto.Size(out) > budget && len(out.Rows) > 1 {
		out.Rows = out.Rows[1:]
	}
}

func trimSessionViewPageResponse(out *v1.GetSessionViewPageResponse, requestedBytes int) {
	budget := sessionview.ByteLimit(requestedBytes)
	for proto.Size(out) > budget && len(out.Rows) > 1 {
		out.Rows = out.Rows[1:]
	}
}

type viewCursor struct {
	Session  string `json:"i"`
	Snapshot int64  `json:"s"`
	Before   int64  `json:"b"`
}

func encodeViewCursor(c viewCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}
func decodeViewCursor(raw string) (viewCursor, error) {
	var c viewCursor
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	if err == nil && (c.Snapshot < 0 || c.Before <= 0) {
		err = errors.New("invalid session view cursor")
	}
	return c, err
}

// GetSessionView catches the rebuildable projection up to the log's committed
// sequence/byte boundary and returns only the newest bounded presentation page.
func (s *Server) GetSessionView(ctx context.Context, req *connect.Request[v1.GetSessionViewRequest]) (*connect.Response[v1.GetSessionViewResponse], error) {
	store, logPath, durableSeq, durableOffset, err := s.sessionViewStore(req.Msg.Project, req.Msg.SessionId)
	if err != nil {
		return nil, sessionViewError(err)
	}
	st, rows, before, err := store.View(ctx, req.Msg.SessionId, logPath, durableSeq, durableOffset, int(req.Msg.MaxRows), int(req.Msg.MaxBytes))
	if err != nil {
		return nil, sessionViewError(err)
	}
	if st.AwaitingJobs {
		// Delegated work never survives its session: a log that ended on an
		// awaiting idle report but is no longer live has nothing left running.
		if _, live := s.mgr.Get(req.Msg.SessionId); !live {
			st.AwaitingJobs = false
		}
	}
	out := &v1.GetSessionViewResponse{State: presentationState(st)}
	for _, row := range rows {
		out.Rows = append(out.Rows, presentationRow(row))
	}
	if before > 0 {
		out.EarlierCursor = encodeViewCursor(viewCursor{Session: req.Msg.SessionId, Snapshot: st.IndexedThrough, Before: before})
	}
	originalRows := len(out.Rows)
	trimSessionViewResponse(out, int(req.Msg.MaxBytes))
	if len(out.Rows) < originalRows {
		out.EarlierCursor = encodeViewCursor(viewCursor{Session: req.Msg.SessionId, Snapshot: st.IndexedThrough, Before: out.Rows[0].PositionSeq})
	}
	if proto.Size(out) > sessionview.ByteLimit(int(req.Msg.MaxBytes)) {
		return nil, sessionViewError(errors.New("session view response exceeds encoded byte limit"))
	}
	return connect.NewResponse(out), nil
}

func (s *Server) GetSessionViewPage(ctx context.Context, req *connect.Request[v1.GetSessionViewPageRequest]) (*connect.Response[v1.GetSessionViewPageResponse], error) {
	cursor, err := decodeViewCursor(req.Msg.Cursor)
	if err != nil || cursor.Session != req.Msg.SessionId {
		if err == nil {
			err = errors.New("session view cursor belongs to another session")
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	store, logPath, durableSeq, durableOffset, err := s.sessionViewStore(req.Msg.Project, req.Msg.SessionId)
	if err != nil {
		return nil, sessionViewError(err)
	}
	st, rows, before, err := store.EarlierPage(ctx, req.Msg.SessionId, logPath, durableSeq, durableOffset, cursor.Before, int(req.Msg.MaxRows), int(req.Msg.MaxBytes))
	if err != nil {
		return nil, sessionViewError(err)
	}
	if st.IndexedThrough < cursor.Snapshot {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("session view index is behind cursor snapshot"))
	}
	out := &v1.GetSessionViewPageResponse{IndexedThroughSeq: st.IndexedThrough}
	for _, row := range rows {
		out.Rows = append(out.Rows, presentationRow(row))
	}
	if before > 0 {
		out.EarlierCursor = encodeViewCursor(viewCursor{Session: req.Msg.SessionId, Snapshot: cursor.Snapshot, Before: before})
	}
	originalRows := len(out.Rows)
	trimSessionViewPageResponse(out, int(req.Msg.MaxBytes))
	if len(out.Rows) < originalRows {
		out.EarlierCursor = encodeViewCursor(viewCursor{Session: req.Msg.SessionId, Snapshot: cursor.Snapshot, Before: out.Rows[0].PositionSeq})
	}
	if proto.Size(out) > sessionview.ByteLimit(int(req.Msg.MaxBytes)) {
		return nil, sessionViewError(errors.New("session view page exceeds encoded byte limit"))
	}
	return connect.NewResponse(out), nil
}

func (s *Server) GetSessionViewDetail(ctx context.Context, req *connect.Request[v1.GetSessionViewDetailRequest]) (*connect.Response[v1.GetSessionViewDetailResponse], error) {
	store, logPath, durableSeq, durableOffset, err := s.sessionViewStore(req.Msg.Project, req.Msg.SessionId)
	if err != nil {
		return nil, sessionViewError(err)
	}
	_, row, err := store.CurrentDetail(ctx, req.Msg.SessionId, logPath, req.Msg.RowId, durableSeq, durableOffset)
	if err != nil {
		return nil, sessionViewError(err)
	}
	return connect.NewResponse(&v1.GetSessionViewDetailResponse{Row: presentationRow(row)}), nil
}

// SubscribeSessionView hands off from an exact indexed snapshot sequence to the
// durable log subscription. Durable events become row upserts/tombstones; only
// transient live-tail events are still sent as raw events. A client that names
// its snapshot's index generation gets a reset instead of updates once the
// index has been rebuilt, since rebuilt rows carry no tombstones for its view.
func (s *Server) SubscribeSessionView(ctx context.Context, req *connect.Request[v1.SubscribeSessionViewRequest], stream *connect.ServerStream[v1.SessionViewUpdate]) error {
	sess, ok := s.mgr.Get(req.Msg.SessionId)
	if !ok {
		return connect.NewError(connect.CodeNotFound, errNoSession)
	}
	store, logPath, durableSeq, durableOffset, err := s.sessionViewStore("", req.Msg.SessionId)
	if err != nil {
		return sessionViewError(err)
	}
	checkGeneration := req.Msg.IndexGeneration != nil
	generation := req.Msg.GetIndexGeneration()
	reset := func() error { return stream.Send(&v1.SessionViewUpdate{IndexRebuilt: true}) }
	if checkGeneration {
		// Catch up first so a source change nobody has indexed yet is caught here.
		st, err := store.CatchUpBounded(ctx, req.Msg.SessionId, logPath, durableSeq, durableOffset)
		if err != nil {
			return sessionViewError(err)
		}
		if st.Generation != generation {
			return reset()
		}
	}
	ch, cancel := sess.Log().Subscribe(int(req.Msg.FromSeq))
	defer cancel()
	delivered := req.Msg.FromSeq
	keepalive := time.NewTimer(s.viewKeepalive)
	defer keepalive.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-keepalive.C:
			// A quiet session can still be rebuilt by another client's read.
			if checkGeneration {
				current, err := store.Generation(ctx, req.Msg.SessionId)
				if err != nil {
					return sessionViewError(err)
				}
				if current != generation {
					return reset()
				}
			}
			if err := stream.Send(&v1.SessionViewUpdate{}); err != nil {
				return err
			}
			keepalive.Reset(s.viewKeepalive)
		case ev, open := <-ch:
			// Any traffic defers the next keepalive. Go 1.23+ timers make
			// Reset safe without draining.
			keepalive.Reset(s.viewKeepalive)
			if !open {
				return nil
			}
			if ev.Transient || ev.Seq == 0 {
				if err := stream.Send(&v1.SessionViewUpdate{TransientEvent: toProto(ev)}); err != nil {
					return err
				}
				continue
			}
			if int64(ev.Seq) <= delivered {
				continue
			}
			durableSeq, durableOffset := sess.Log().DurableBoundary()
			st, rows, deleted, err := store.ChangesSince(ctx, req.Msg.SessionId, logPath, int64(durableSeq), durableOffset, delivered)
			if err != nil {
				return sessionViewError(err)
			}
			if checkGeneration && st.Generation != generation {
				return reset()
			}
			out := &v1.SessionViewUpdate{Seq: st.IndexedThrough, State: presentationState(st), DeletedRowIds: deleted}
			for _, row := range rows {
				out.UpsertedRows = append(out.UpsertedRows, presentationRow(row))
			}
			if err := stream.Send(out); err != nil {
				return err
			}
			delivered = st.IndexedThrough
		}
	}
}

// GetSessionAttachment returns one retained picture referenced by a user_input
// event. Authentication is applied by the common SessionService handler.
func (s *Server) GetSessionAttachment(_ context.Context, req *connect.Request[v1.GetSessionAttachmentRequest]) (*connect.Response[v1.GetSessionAttachmentResponse], error) {
	if strings.TrimSpace(req.Msg.SessionId) == "" || strings.TrimSpace(req.Msg.AttachmentId) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("session_id and attachment_id are required"))
	}
	data, mediaType, err := s.mgr.SessionAttachment(req.Msg.Project, req.Msg.SessionId, req.Msg.AttachmentId)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.GetSessionAttachmentResponse{Data: data, MediaType: mediaType}), nil
}

// GetCommitDiff returns a commit's `git show` diff (stat + patch) so the
// transcript can drill into what an agent committed from a commit_made row.
// The diff is capped at maxCommitDiffBytes (truncated at a
// line boundary) to bound the wire payload and the client render; the client
// renders a truncation notice when truncated is set.
func (s *Server) GetCommitDiff(_ context.Context, req *connect.Request[v1.GetCommitDiffRequest]) (*connect.Response[v1.GetCommitDiffResponse], error) {
	if strings.TrimSpace(req.Msg.Sha) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("sha is required"))
	}
	diff, err := s.mgr.CommitDiff(req.Msg.Project, req.Msg.Sha)
	if err != nil {
		// An unknown project or a bad/unknown sha (git can't resolve it) is a
		// not-found from the caller's perspective, not a server fault.
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	truncated := false
	if len(diff) > maxCommitDiffBytes {
		cut := maxCommitDiffBytes
		// Truncate at a line boundary so the client never renders a half-line.
		if nl := strings.LastIndexByte(diff[:cut], '\n'); nl > 0 {
			cut = nl + 1
		}
		diff = diff[:cut]
		truncated = true
	}
	return connect.NewResponse(&v1.GetCommitDiffResponse{Diff: diff, Truncated: truncated}), nil
}

// maxCommitDiffBytes caps the diff returned by GetCommitDiff (~1 MiB) so a huge
// commit can never blow up the wire payload or the client's render.
const maxCommitDiffBytes = 1 << 20

// ListCommits pages a branch's git history with session/task links.
func (s *Server) ListCommits(_ context.Context, req *connect.Request[v1.ListCommitsRequest]) (*connect.Response[v1.ListCommitsResponse], error) {
	page, err := s.mgr.ListCommits(req.Msg.Project, req.Msg.Branch, int(req.Msg.Limit), req.Msg.Cursor)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject), errors.Is(err, session.ErrInvalidCommitQuery):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrNotGitRepo):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	resp := &v1.ListCommitsResponse{NextCursor: page.NextCursor, Branch: page.Branch}
	for _, c := range page.Commits {
		resp.Commits = append(resp.Commits, &v1.CommitSummary{
			Sha:          c.SHA,
			Subject:      c.Subject,
			AuthorName:   c.AuthorName,
			AuthorEmail:  c.AuthorEmail,
			AuthoredAt:   rfc3339(c.AuthoredAt),
			CommittedAt:  rfc3339(c.CommittedAt),
			Parents:      c.Parents,
			FilesChanged: int32(c.Files),
			Additions:    c.Additions,
			Deletions:    c.Deletions,
			SessionId:    c.SessionID,
			SessionTitle: c.SessionTitle,
			TaskId:       c.TaskID,
		})
	}
	for _, b := range page.Branches {
		resp.Branches = append(resp.Branches, &v1.BranchRef{
			Name: b.Name, Sha: b.SHA, Current: b.Current, WorkstreamId: b.WorkstreamID, TaskId: b.TaskID,
		})
	}
	return connect.NewResponse(resp), nil
}

// rfc3339 formats a timestamp using the same precision as toProto, returning ""
// for a zero time so absent timestamps serialize as empty rather than a sentinel.
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format("2006-01-02T15:04:05.000Z07:00")
}

// Subscribe streams a session's events, replaying those with seq > from_seq and
// then delivering live ones until the client disconnects.
func (s *Server) Subscribe(ctx context.Context, req *connect.Request[v1.SubscribeRequest], stream *connect.ServerStream[v1.Event]) error {
	sess, ok := s.mgr.Get(req.Msg.SessionId)
	if !ok {
		return connect.NewError(connect.CodeNotFound, errNoSession)
	}
	ch, cancel := sess.Log().Subscribe(int(req.Msg.FromSeq))
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, open := <-ch:
			if !open {
				return nil // log closed
			}
			if err := stream.Send(toProto(ev)); err != nil {
				return err
			}
		}
	}
}

const (
	maxInputImages    = 4
	maxInputImageSize = 5 << 20 // 5 MiB each, before base64 transport expansion
)

var allowedInputImages = map[string]string{
	"image/jpeg": "image/jpeg",
	"image/png":  "image/png",
	"image/gif":  "image/gif",
	"image/webp": "image/webp",
}

func validateInputImages(attachments []*v1.ImageAttachment) ([]engine.Image, error) {
	images := make([]engine.Image, 0, len(attachments))
	for _, image := range attachments {
		if image == nil {
			return nil, errors.New("picture attachment is missing")
		}
		if len(image.Data) == 0 || len(image.Data) > maxInputImageSize {
			return nil, fmt.Errorf("each picture must be between 1 byte and %d MiB", maxInputImageSize>>20)
		}
		declared := strings.ToLower(strings.TrimSpace(image.MediaType))
		if _, ok := allowedInputImages[declared]; !ok {
			return nil, fmt.Errorf("unsupported picture type %q", image.MediaType)
		}
		detected := http.DetectContentType(image.Data)
		if detected != declared {
			return nil, fmt.Errorf("picture content is %s, not %s", detected, declared)
		}
		// Bound pixel dimensions so accumulated history never trips the
		// provider's strict many-image cap (see imagefit).
		fitted, err := imagefit.Fit(image.Data, declared, imagefit.MaxEdge)
		if err != nil {
			return nil, fmt.Errorf("picture %q could not be decoded: %w", image.Filename, err)
		}
		images = append(images, engine.Image{
			Base64: base64.StdEncoding.EncodeToString(fitted.Data), MediaType: fitted.MediaType,
			Filename: filepath.Base(image.Filename),
		})
	}
	return images, nil
}

// checkInputImages applies the full attachment policy (count cap + per-picture
// validation) and returns a ready-to-use connect error, so StartSession and
// SendInput cannot drift apart on what a valid picture is.
func checkInputImages(attachments []*v1.ImageAttachment) ([]engine.Image, error) {
	if len(attachments) == 0 {
		return nil, nil
	}
	if len(attachments) > maxInputImages {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("at most %d pictures may be sent", maxInputImages))
	}
	images, err := validateInputImages(attachments)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return images, nil
}

// SendInput delivers user text and optional pictures: it answers a pending
// question only for text-only input, otherwise queues a multimodal instruction.
// A session the daemon no longer holds is reopened from its persisted log
// first, so sending to an opened session never needs a separate resume step.
func (s *Server) SendInput(_ context.Context, req *connect.Request[v1.SendInputRequest]) (*connect.Response[v1.SendInputResponse], error) {
	if strings.TrimSpace(req.Msg.Text) == "" && len(req.Msg.Images) == 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("message must contain text or a picture"))
	}
	images, err := checkInputImages(req.Msg.Images)
	if err != nil {
		return nil, err
	}
	sess, err := s.mgr.ReopenForInput(req.Msg.SessionId)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, errNoSession)
		case errors.Is(err, session.ErrDisabledModel):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	input := engine.UserMessage{Text: req.Msg.Text, Images: images}
	if err := sess.SendInputMessage(input); err != nil {
		code := connect.CodeResourceExhausted
		if sess.Refused() || (len(input.Images) > 0 && sess.PendingQuestion()) {
			// Refused: the provider safety-refused the last turn and new input is
			// gated until a model switch / retry — a precondition
			// failure, not backpressure.
			code = connect.CodeFailedPrecondition
		}
		return nil, connect.NewError(code, err)
	}
	s.mgr.TouchProjectWorkspace(sess.Workspace)
	return connect.NewResponse(&v1.SendInputResponse{}), nil
}

// Interrupt requests a graceful pause-to-steer of a running session. It pauses
// at the next safe checkpoint without aborting a tool.
func (s *Server) Interrupt(_ context.Context, req *connect.Request[v1.InterruptRequest]) (*connect.Response[v1.InterruptResponse], error) {
	sess, ok := s.mgr.Get(req.Msg.SessionId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errNoSession)
	}
	if err := sess.Interrupt(); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.InterruptResponse{}), nil
}

// SetPlanOnly toggles a live chat session's plan-only guardrail.
func (s *Server) SetPlanOnly(_ context.Context, req *connect.Request[v1.SetPlanOnlyRequest]) (*connect.Response[v1.SetPlanOnlyResponse], error) {
	sess, ok := s.mgr.Get(req.Msg.SessionId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errNoSession)
	}
	if err := sess.SetPlanOnly(req.Msg.PlanOnly); err != nil {
		if errors.Is(err, session.ErrPlanOnlyMode) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.SetPlanOnlyResponse{}), nil
}

// Resume continues a paused session (optionally after SendInput corrections),
// continuing the same loop/conversation.
func (s *Server) Resume(ctx context.Context, req *connect.Request[v1.ResumeRequest]) (*connect.Response[v1.ResumeResponse], error) {
	sess, ok := s.mgr.Get(req.Msg.SessionId)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errNoSession)
	}
	var err error
	if req.Msg.Rollover {
		err = sess.Rollover(ctx)
	} else {
		err = sess.Resume()
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.ResumeResponse{}), nil
}

// StopSession hard-terminates a running session: it cancels the
// agent loop, closes the log, and removes the session from the daemon. Distinct
// from Interrupt's graceful pause — there is no resume.
func (s *Server) StopSession(_ context.Context, req *connect.Request[v1.StopSessionRequest]) (*connect.Response[v1.StopSessionResponse], error) {
	if err := s.mgr.Stop(req.Msg.SessionId); err != nil {
		if errors.Is(err, session.ErrUnknownSession) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		var unjoined *jobs.UnjoinedError
		if errors.As(err, &unjoined) {
			// The session stopped, but a job's process could not be confirmed stopped.
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.StopSessionResponse{}), nil
}

// ResumeSession re-opens a persisted session on its existing event log
// ("resume = replay"): the coordinator is re-instantiated with
// history reconstructed from the log and new activity appends to the same
// continuous events.jsonl. Idempotent if the session is already live.
func (s *Server) ResumeSession(_ context.Context, req *connect.Request[v1.ResumeSessionRequest]) (*connect.Response[v1.ResumeSessionResponse], error) {
	sess, err := s.mgr.Reopen(req.Msg.Project, req.Msg.SessionId)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		case errors.Is(err, session.ErrDisabledModel):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.ResumeSessionResponse{
		SessionId: sess.ID,
		Mode:      sess.Mode,
		Status:    string(sess.Status()),
		Workspace: sess.Workspace,
	}), nil
}

func (s *Server) ForkSession(_ context.Context, req *connect.Request[v1.ForkSessionRequest]) (*connect.Response[v1.ForkSessionResponse], error) {
	fork, err := s.mgr.ForkSession(req.Msg.Project, req.Msg.SessionId, int(req.Msg.AtSeq))
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject), errors.Is(err, session.ErrInvalidForkPoint):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrUnknownSession):
			return nil, connect.NewError(connect.CodeNotFound, err)
		case errors.Is(err, session.ErrForkUnsupported):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.ForkSessionResponse{SessionId: fork.SessionID, Text: fork.Text}), nil
}

// sessionForAnswer resolves the session an answer RPC targets. A session that
// is no longer live (e.g. the daemon restarted while it waited in ask_user) is
// reopened when its persisted log still ends on that unanswered question, which
// Reopen restores as a live gate — so the answer lands instead of failing with
// "no such session". Anything else is not resumed as a side effect of answering.
func (s *Server) sessionForAnswer(id string) (*session.Session, error) {
	sess, err := s.mgr.ReopenForAnswer(id)
	switch {
	case err == nil:
		return sess, nil
	case errors.Is(err, session.ErrUnknownSession):
		return nil, connect.NewError(connect.CodeNotFound, errNoSession)
	case errors.Is(err, session.ErrNoPendingQuestion):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, session.ErrDisabledModel):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	default:
		return nil, connect.NewError(connect.CodeInternal, err)
	}
}

// AnswerQuestion responds to a question the coordinator asked via ask_user.
func (s *Server) AnswerQuestion(_ context.Context, req *connect.Request[v1.AnswerQuestionRequest]) (*connect.Response[v1.AnswerQuestionResponse], error) {
	sess, err := s.sessionForAnswer(req.Msg.SessionId)
	if err != nil {
		return nil, err
	}
	if seq := req.Msg.ExpectedQuestionSeq; seq > 0 {
		err = sess.AnswerOptionAt(seq, int(req.Msg.OptionIndex), req.Msg.Text)
	} else {
		err = sess.AnswerOption(int(req.Msg.OptionIndex), req.Msg.Text)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	s.mgr.TouchProjectWorkspace(sess.Workspace)
	return connect.NewResponse(&v1.AnswerQuestionResponse{}), nil
}

// AnswerQuestions responds to a batch of questions the coordinator asked via a
// single ask_user call. Answers are positional: the i-th answer answers the
// i-th question.
func (s *Server) AnswerQuestions(_ context.Context, req *connect.Request[v1.AnswerQuestionsRequest]) (*connect.Response[v1.AnswerQuestionsResponse], error) {
	sess, err := s.sessionForAnswer(req.Msg.SessionId)
	if err != nil {
		return nil, err
	}
	idxs := make([]int, len(req.Msg.Answers))
	texts := make([]string, len(req.Msg.Answers))
	for i, a := range req.Msg.Answers {
		idxs[i] = int(a.OptionIndex)
		texts[i] = a.Text
	}
	if err := sess.AnswerBatch(idxs, texts); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	s.mgr.TouchProjectWorkspace(sess.Workspace)
	return connect.NewResponse(&v1.AnswerQuestionsResponse{}), nil
}

// ListModels enumerates configured logical models and role assignments for the
// settings overlay. A session-scoped request returns one synchronized snapshot
// of that live session; an empty session id returns persisted global defaults.
// Thinking resolves from each assigned model (the first reviewer model).
func (s *Server) ListModels(_ context.Context, req *connect.Request[v1.ListModelsRequest]) (*connect.Response[v1.ListModelsResponse], error) {
	var models []*v1.ModelInfo
	for _, m := range s.mgr.Models() {
		mi := &v1.ModelInfo{Name: m.Name, Backend: m.Backend, Model: m.Model, Priced: m.Pricing.Configured, Disabled: m.Disabled,
			SubagentDisabled: m.SubagentDisabled, ThinkingLevels: m.ThinkingLevels}
		// Only attach the optional price_* fields when pricing is configured so an
		// unset rate stays nil on the wire: the TUI must never invent a
		// cost for an unpriced model.
		if m.Pricing.Configured {
			mi.PriceInput = proto.Float64(m.Pricing.Input)
			mi.PriceOutput = proto.Float64(m.Pricing.Output)
			mi.PriceCacheRead = proto.Float64(m.Pricing.CacheRead)
			mi.PriceCacheWrite = proto.Float64(m.Pricing.CacheWrite)
		}
		models = append(models, mi)
	}
	var coord, impl, ct, it, rt string
	var revs []string
	if req.Msg.SessionId == "" {
		coord, impl, revs = s.mgr.Roles()
		ct, it, rt = s.mgr.ThinkingLevels()
	} else {
		sess, ok := s.mgr.Get(req.Msg.SessionId)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, errNoSession)
		}
		coord, impl, revs, ct, it, rt = sess.RoleConfigSnapshot()
	}
	return connect.NewResponse(&v1.ListModelsResponse{
		Models: models, Coordinator: coord, Implementer: impl, Reviewers: revs,
		CoordinatorThinking: ct, ImplementerThinking: it, ReviewersThinking: rt,
		WorkImplementation: s.mgr.WorkImplementation(),
	}), nil
}

// modelConfigToConfig translates a proto ModelConfig into a config.Model. Only
// key_env references move through — never secret values.
func modelConfigToConfig(mc *v1.ModelConfig) config.Model {
	return config.Model{
		Backend:          mc.Backend,
		BaseURL:          mc.BaseUrl,
		Model:            mc.Model,
		KeyEnv:           mc.KeyEnv,
		Auth:             mc.Auth,
		Disabled:         mc.GetDisabled(),
		SubagentDisabled: mc.GetSubagentDisabled(),
		Notes:            strings.TrimSpace(mc.GetNotes()),
		Subscription:     strings.TrimSpace(mc.GetSubscription()),
		Thinking:         mc.Thinking,
		Effort:           mc.Effort,
		ThinkingDisplay:  mc.ThinkingDisplay,
		ThinkingLevels:   mc.GetThinkingLevels().GetLevels(),
		PriceInput:       mc.PriceInput,
		PriceOutput:      mc.PriceOutput,
		PriceCacheRead:   mc.PriceCacheRead,
		PriceCacheWrite:  mc.PriceCacheWrite,
	}
}

// configToModelConfig translates a config.Model (under logical name) into a
// proto ModelConfig for editing in the settings overlay.
func configToModelConfig(name string, m config.Model) *v1.ModelConfig {
	var levels *v1.ThinkingLevelList
	if len(m.ThinkingLevels) > 0 {
		levels = &v1.ThinkingLevelList{Levels: append([]string(nil), m.ThinkingLevels...)}
	}
	return &v1.ModelConfig{
		Name:             name,
		Backend:          m.Backend,
		BaseUrl:          m.BaseURL,
		Model:            m.Model,
		KeyEnv:           m.KeyEnv,
		Auth:             m.Auth,
		Disabled:         proto.Bool(m.Disabled),
		SubagentDisabled: proto.Bool(m.SubagentDisabled),
		Notes:            proto.String(m.Notes),
		Subscription:     proto.String(m.Subscription),
		Thinking:         m.Thinking,
		Effort:           m.Effort,
		ThinkingDisplay:  m.ThinkingDisplay,
		ThinkingLevels:   levels,
		PriceInput:       m.PriceInput,
		PriceOutput:      m.PriceOutput,
		PriceCacheRead:   m.PriceCacheRead,
		PriceCacheWrite:  m.PriceCacheWrite,
	}
}

// UpsertModel adds or replaces a logical model backend at runtime.
// The change takes effect on the next turn/spawn and is always written back to
// ycc.toml so settings edits survive a restart. The request's persist flag is
// retained for wire compatibility but ignored — persistence is unconditional.
func (s *Server) UpsertModel(_ context.Context, req *connect.Request[v1.UpsertModelRequest]) (*connect.Response[v1.UpsertModelResponse], error) {
	mc := req.Msg.Model
	if mc == nil || mc.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("model name is required"))
	}
	model := modelConfigToConfig(mc)
	if err := validateModelCredentials(model.KeyEnv, model.BaseURL, model.Auth == "oauth"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if current, ok := s.mgr.GetModel(mc.Name); ok {
		// Context budgets and modalities are TOML-level model fields, not
		// interactive connection-form fields. Preserve them when that form edits
		// another part of the model record.
		model.ContextWindow = current.ContextWindow
		model.ContextSafeFraction = current.ContextSafeFraction
		model.Modalities = current.Modalities
		if mc.Notes == nil {
			// Older clients do not send notes; keep the stored advice.
			model.Notes = current.Notes
		}
		if mc.Subscription == nil {
			// Older clients do not send the pin; keep the stored one.
			model.Subscription = current.Subscription
		}
		if mc.ThinkingLevels == nil {
			// Older clients do not send the override; keep the stored one.
			model.ThinkingLevels = current.ThinkingLevels
		}
		if mc.Disabled == nil {
			// Older clients do not know the availability field. Preserve an existing
			// disabled state when they edit another part of the full model record.
			model.Disabled = current.Disabled
		}
		if mc.SubagentDisabled == nil {
			model.SubagentDisabled = current.SubagentDisabled
		}
	}
	if err := s.mgr.UpsertModel(mc.Name, model, true); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.UpsertModelResponse{}), nil
}

// RemoveModel deletes a logical model backend. It is rejected if a
// role still references it. Like UpsertModel the change is always written back
// to ycc.toml; the request's persist flag is ignored.
func (s *Server) RemoveModel(_ context.Context, req *connect.Request[v1.RemoveModelRequest]) (*connect.Response[v1.RemoveModelResponse], error) {
	if req.Msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("model name is required"))
	}
	if err := s.mgr.RemoveModel(req.Msg.Name, true); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.RemoveModelResponse{}), nil
}

// GetModelConfig returns a model backend's full record for editing.
func (s *Server) GetModelConfig(_ context.Context, req *connect.Request[v1.GetModelConfigRequest]) (*connect.Response[v1.GetModelConfigResponse], error) {
	if req.Msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("model name is required"))
	}
	m, ok := s.mgr.GetModel(req.Msg.Name)
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("unknown model %q", req.Msg.Name))
	}
	return connect.NewResponse(&v1.GetModelConfigResponse{Model: configToModelConfig(req.Msg.Name, m)}), nil
}

// DiscoverModels lists the model ids available from a backend connection so the
// connection form can offer them for selection. On a
// discovery failure it degrades to curated defaults rather than erroring, so the
// form is always usable offline / without a key.
func (s *Server) DiscoverModels(ctx context.Context, req *connect.Request[v1.DiscoverModelsRequest]) (*connect.Response[v1.DiscoverModelsResponse], error) {
	backend := req.Msg.Backend
	if backend == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("backend is required"))
	}
	// Anthropic discovery can fall back to stored OAuth even without key_env.
	if err := validateModelCredentials(req.Msg.KeyEnv, req.Msg.BaseUrl, backend == "anthropic"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	credenv.Register(req.Msg.KeyEnv)
	ids, err := s.mgr.DiscoverModels(ctx, backend, req.Msg.BaseUrl, req.Msg.KeyEnv)
	if err != nil || len(ids) == 0 {
		curated := config.CuratedModelIDs(backend)
		note := "using curated defaults"
		if err != nil {
			note = "discovery failed (" + err.Error() + "); using curated defaults"
		} else if len(ids) == 0 {
			note = "backend returned no models; using curated defaults"
		}
		return connect.NewResponse(&v1.DiscoverModelsResponse{
			ModelIds: curated, FromNetwork: false, Note: note,
		}), nil
	}
	return connect.NewResponse(&v1.DiscoverModelsResponse{
		ModelIds: ids, FromNetwork: true, Note: fmt.Sprintf("%d models from %s", len(ids), backend),
	}), nil
}

func validateModelCredentials(keyEnv, baseURL string, oauth bool) error {
	if err := credenv.ValidateKeyRef(keyEnv); err != nil {
		return err
	}
	if keyEnv != "" || oauth {
		return credenv.ValidateCredentialURL(baseURL)
	}
	return nil
}

const modelProbeTimeout = 30 * time.Second

func modelProbeFailureMessage(kind engine.APIErrorKind) string {
	switch kind {
	case engine.KindAuth:
		return "Provider authentication failed. Check the authentication mode and provider login or API key reference."
	case engine.KindInvalidRequest, engine.KindContextLength:
		return "The provider rejected the model request. Check the backend, base URL, model id, and reasoning settings."
	case engine.KindRateLimit:
		return "The provider rate-limited the model test. Try again later."
	case engine.KindOverloaded, engine.KindServer:
		return "The provider is temporarily unavailable. Try again later."
	case engine.KindNetwork:
		return "The daemon could not reach the configured provider endpoint."
	case engine.KindTimeout:
		return "The model test timed out."
	default:
		return "The model test failed before a usable response was received. Check the provider login or API key, endpoint, and model id."
	}
}

// TestModel runs one small inference request against the unsaved model draft.
// Provider failures are returned as diagnostic data rather than Connect errors:
// in particular, a provider 401 must not look like failed daemon authentication
// to a remote client. The isolated probe registry never mutates or persists the
// manager's live configuration.
func (s *Server) TestModel(ctx context.Context, req *connect.Request[v1.TestModelRequest]) (*connect.Response[v1.TestModelResponse], error) {
	return s.testModel(ctx, req, modelProbeTimeout)
}

func (s *Server) testModel(ctx context.Context, req *connect.Request[v1.TestModelRequest], timeout time.Duration) (*connect.Response[v1.TestModelResponse], error) {
	mc := req.Msg.Model
	if mc == nil || strings.TrimSpace(mc.Name) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("model name is required"))
	}
	model := modelConfigToConfig(mc)
	if err := validateModelCredentials(model.KeyEnv, model.BaseURL, model.Auth == "oauth"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if err := model.Validate(mc.Name); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	duration, err := config.ProbeModel(probeCtx, mc.Name, model)
	durationMS := duration.Milliseconds()
	if err == nil {
		return connect.NewResponse(&v1.TestModelResponse{
			Success: true, Message: "Model responded successfully.", DurationMs: durationMS,
		}), nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		code := connect.CodeCanceled
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			code = connect.CodeDeadlineExceeded
		}
		return nil, connect.NewError(code, ctxErr)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return connect.NewResponse(&v1.TestModelResponse{
			Message: "Model test timed out.", DurationMs: durationMS,
			ErrorKind: string(engine.KindTimeout),
		}), nil
	}
	info := engine.ClassifyAPIError(err)
	return connect.NewResponse(&v1.TestModelResponse{
		Message: modelProbeFailureMessage(info.Kind), DurationMs: durationMS,
		ErrorKind: string(info.Kind), Status: int32(info.Status),
	}), nil
}

// reviewTierToProto translates a config-form tier listing into the wire shape.
func reviewTierToProto(l config.ReviewTierListing) *v1.ReviewTierInfo {
	out := &v1.ReviewTierInfo{
		Name:        l.Name,
		Strategy:    l.Tier.Strategy,
		Description: l.Tier.Description,
		Prompt:      l.Tier.Prompt,
		Models:      l.Tier.Models,
		Builtin:     l.Builtin,
		Configured:  l.Configured,
	}
	for _, rv := range l.Tier.Reviewers {
		out.Reviewers = append(out.Reviewers, &v1.ReviewerSlot{
			Name: rv.Name, Model: rv.Model, Prompt: rv.Prompt, Thinking: rv.Thinking,
		})
	}
	return out
}

// protoToReviewTier translates the wire shape into a config.ReviewTier (the
// derived builtin/configured flags are ignored on the way in).
func protoToReviewTier(t *v1.ReviewTierInfo) config.ReviewTier {
	out := config.ReviewTier{
		Strategy:    t.Strategy,
		Description: t.Description,
		Prompt:      t.Prompt,
		Models:      t.Models,
	}
	for _, rv := range t.Reviewers {
		out.Reviewers = append(out.Reviewers, config.Reviewer{
			Name: rv.Name, Model: rv.Model, Prompt: rv.Prompt, Thinking: rv.Thinking,
		})
	}
	return out
}

// ListReviewTiers returns the effective review tiers (built-ins overlaid with
// configured entries) plus the effective default tier.
func (s *Server) ListReviewTiers(_ context.Context, _ *connect.Request[v1.ListReviewTiersRequest]) (*connect.Response[v1.ListReviewTiersResponse], error) {
	listings, def := s.mgr.ReviewTierConfigs()
	resp := &v1.ListReviewTiersResponse{DefaultTier: def}
	for _, l := range listings {
		resp.Tiers = append(resp.Tiers, reviewTierToProto(l))
	}
	return connect.NewResponse(resp), nil
}

// UpsertReviewTier adds or replaces a configured review tier; always persisted
// to ycc.toml. Validation matches config load.
func (s *Server) UpsertReviewTier(_ context.Context, req *connect.Request[v1.UpsertReviewTierRequest]) (*connect.Response[v1.UpsertReviewTierResponse], error) {
	t := req.Msg.Tier
	if t == nil || strings.TrimSpace(t.Name) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("tier name is required"))
	}
	if err := s.mgr.UpsertReviewTier(t.Name, protoToReviewTier(t)); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.UpsertReviewTierResponse{}), nil
}

// RemoveReviewTier deletes a configured review tier entry (a built-in name
// reverts to built-in behaviour); always persisted.
func (s *Server) RemoveReviewTier(_ context.Context, req *connect.Request[v1.RemoveReviewTierRequest]) (*connect.Response[v1.RemoveReviewTierResponse], error) {
	if req.Msg.Name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("tier name is required"))
	}
	if err := s.mgr.RemoveReviewTier(req.Msg.Name); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&v1.RemoveReviewTierResponse{}), nil
}

// SetReviewDefault sets reviews.default (empty clears it back to standard);
// always persisted.
func (s *Server) SetReviewDefault(_ context.Context, req *connect.Request[v1.SetReviewDefaultRequest]) (*connect.Response[v1.SetReviewDefaultResponse], error) {
	if err := s.mgr.SetReviewDefault(req.Msg.Name); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.SetReviewDefaultResponse{}), nil
}

// SetRoleConfig reassigns per-role logical models. A live session id changes
// only that session; an empty session id updates the persisted global default.
func (s *Server) SetRoleConfig(_ context.Context, req *connect.Request[v1.SetRoleConfigRequest]) (*connect.Response[v1.SetRoleConfigResponse], error) {
	if req.Msg.SessionId != "" {
		sess, ok := s.mgr.Get(req.Msg.SessionId)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, errNoSession)
		}
		if err := sess.SetRoleConfig(req.Msg.Coordinator, req.Msg.Implementer, req.Msg.Reviewers); err != nil {
			if errors.Is(err, config.ErrModelDisabled) {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err)
			}
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return connect.NewResponse(&v1.SetRoleConfigResponse{}), nil
	}
	// No session target: persist the default assignment for future sessions.
	if err := s.mgr.SetRoles(req.Msg.Coordinator, req.Msg.Implementer, req.Msg.Reviewers); err != nil {
		if errors.Is(err, config.ErrModelDisabled) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.SetRoleConfigResponse{}), nil
}

// SetThinking maps a role (empty = all roles) to its currently assigned model(s)
// and sets their thinking level. With a session id the level applies to that
// live session only; without one, the current default role assignments are
// resolved and the level is saved in their model entries.
func (s *Server) SetThinking(_ context.Context, req *connect.Request[v1.SetThinkingRequest]) (*connect.Response[v1.SetThinkingResponse], error) {
	if req.Msg.SessionId != "" {
		sess, ok := s.mgr.Get(req.Msg.SessionId)
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, errNoSession)
		}
		if err := sess.SetThinking(req.Msg.Role, req.Msg.Level); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return connect.NewResponse(&v1.SetThinkingResponse{}), nil
	}
	if err := s.mgr.SetThinking(req.Msg.Role, req.Msg.Level); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.SetThinkingResponse{}), nil
}

// SetWorkImplementation persists the work-mode coordinator strategy. A
// coordinator's toolset and system prompt are fixed at session start, so the new
// default applies to the next session and does not rebuild live loops.
func (s *Server) SetWorkImplementation(_ context.Context, req *connect.Request[v1.SetWorkImplementationRequest]) (*connect.Response[v1.SetWorkImplementationResponse], error) {
	if err := s.mgr.SetWorkImplementation(req.Msg.Implementation); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	return connect.NewResponse(&v1.SetWorkImplementationResponse{}), nil
}

// ListBacklog returns summary rows for the backlog, with per-task readiness
// derived from dependency status. Read-only.
func (s *Server) ListBacklog(_ context.Context, req *connect.Request[v1.ListBacklogRequest]) (*connect.Response[v1.ListBacklogResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	tasks, err := store.ListMetadata()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	byID := docs.StatusByID(tasks)
	held := s.taskHolders(req.Msg.Project)
	now := time.Now()
	var out []*v1.BacklogTaskSummary
	for _, t := range tasks {
		blocking := docs.BlockingDeps(t, byID)
		out = append(out, &v1.BacklogTaskSummary{
			Id: t.ID, Title: t.Title, Status: string(t.Status), Priority: int32(t.Priority),
			DependsOn: t.DependsOn, Ready: taskReady(t, blocking, now), BlockedBy: blocking, HeldBy: held[t.ID],
			NotBeforeUnix: notBeforeUnix(t), Assignee: t.Assignee,
		})
	}
	return connect.NewResponse(&v1.ListBacklogResponse{Tasks: out}), nil
}

// notBeforeUnix is a task's not_before deferral in Unix seconds, 0 when unset.
func notBeforeUnix(t *docs.Task) int64 {
	if t.NotBefore.IsZero() {
		return 0
	}
	return t.NotBefore.Unix()
}

// taskHolders maps the project's held tasks to their holding live session
// (spec §9.1); nil when the holders cannot be read, which the backlog read
// that resolved the project already rules out.
func (s *Server) taskHolders(project string) map[string]*v1.TaskHolder {
	held, err := s.mgr.TaskHolders(project)
	if err != nil {
		return nil
	}
	out := make(map[string]*v1.TaskHolder, len(held))
	for id, h := range held {
		out[id] = &v1.TaskHolder{SessionId: h.SessionID, Title: h.Title, Loop: h.Loop}
	}
	return out
}

// GetTask returns one task's full detail for the backlog browser.
func (s *Server) GetTask(_ context.Context, req *connect.Request[v1.GetTaskRequest]) (*connect.Response[v1.GetTaskResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	t, err := store.Get(req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	tasks, err := store.ListMetadata()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.GetTaskResponse{Task: s.taskDetail(req.Msg.Project, t, tasks)}), nil
}

// taskDetail projects a task read in full, with readiness from tasks (the
// project's backlog metadata) and its live holder.
func (s *Server) taskDetail(project string, t *docs.Task, tasks []*docs.Task) *v1.TaskDetail {
	blocking := docs.BlockingDeps(t, docs.StatusByID(tasks))
	return &v1.TaskDetail{
		Id: t.ID, Title: t.Title, Status: string(t.Status), Priority: int32(t.Priority),
		DependsOn: t.DependsOn, SpecRefs: t.SpecRefs, Created: t.Created, Updated: t.Updated,
		Body: t.Body, Ready: taskReady(t, blocking, time.Now()), BlockedBy: blocking, Path: t.Path,
		HeldBy: s.taskHolders(project)[t.ID], NotBeforeUnix: notBeforeUnix(t), Assignee: t.Assignee,
	}
}

// taskReady is the summaries' ready bit: no blocking dependency, no pending
// not_before, and not an open owner task (which only the user does).
func taskReady(t *docs.Task, blocking []string, now time.Time) bool {
	return len(blocking) == 0 && !t.DeferredAt(now) && !(t.IsOwnerTask() && t.Status != docs.StatusDone)
}

// GetBacklogGroom reports a project's automatic backlog grooming (spec §6.2):
// whether it is enabled, the live automatic groom, the latest run from
// .ycc/backlog-groom.json, and the standing "decisions needed" proposed task
// the grooms file their flags in. Read-only.
func (s *Server) GetBacklogGroom(_ context.Context, req *connect.Request[v1.GetBacklogGroomRequest]) (*connect.Response[v1.GetBacklogGroomResponse], error) {
	info, err := s.mgr.BacklogGroomInfo(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	resp := &v1.GetBacklogGroomResponse{AutoGroom: info.Enabled, GroomSessionId: info.RunningSession, ChurnThreshold: int32(info.Threshold)}
	if info.Pending >= 0 {
		resp.PendingChanged = proto.Int32(int32(info.Pending))
	}
	if !info.NextEligible.IsZero() {
		resp.NextEligibleUnix = info.NextEligible.Unix()
	}
	if last := info.Last; last.LastSession != "" {
		run := &v1.BacklogGroomRun{
			SessionId: last.LastSession, StartedUnix: last.LastStarted.Unix(), Outcome: last.Outcome,
			Changed: int32(last.Changed), Batch: last.Batch, Deferred: int32(last.Deferred), Report: last.Report,
		}
		if !last.LastFinished.IsZero() {
			run.FinishedUnix = last.LastFinished.Unix()
		}
		resp.LastGroom = run
	}
	if store, err := s.mgr.Backlog(req.Msg.Project); err == nil {
		if tasks, err := store.ListMetadata(); err == nil {
			// Each run rewrites the one proposed task; if several exist, the
			// newest is the live one.
			for _, t := range tasks {
				if t.Status == docs.StatusProposed && strings.EqualFold(strings.TrimSpace(t.Title), orchestrator.BacklogGroomFollowUpTitle) &&
					t.ID > resp.DecisionsTaskId {
					resp.DecisionsTaskId = t.ID
				}
			}
		}
	}
	return connect.NewResponse(resp), nil
}

// UpdateTask changes a backlog task's editable frontmatter or Markdown body.
// Unset fields are left untouched;
// a request with NO mutation fields set is a valid "refresh" that re-reads the
// task file (used after hand-edits in $EDITOR). Backlog edits deliberately do
// NOT take the worktree execution lease: they are small atomic writes
// serialized by the docs.Store directory lock, and the user must be able to
// groom the backlog (e.g. promote proposed → todo) while a session is working.
func (s *Server) UpdateTask(_ context.Context, req *connect.Request[v1.UpdateTaskRequest]) (*connect.Response[v1.UpdateTaskResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	m := req.Msg
	if m.Id == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("id required"))
	}
	// Validate mutations up front so a bad request never touches the store.
	if m.Status != nil {
		switch docs.Status(m.GetStatus()) {
		case docs.StatusProposed, docs.StatusTodo, docs.StatusInProgress, docs.StatusInReview, docs.StatusDone, docs.StatusBlocked:
		default:
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid status %q", m.GetStatus()))
		}
	}
	if m.Priority != nil {
		if p := m.GetPriority(); p < 1 || p > 5 {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority %d out of range (1..5)", p))
		}
	}
	if m.Title != nil && strings.TrimSpace(m.GetTitle()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("title must not be blank"))
	}
	if !m.GetReplaceDependsOn() && len(m.DependsOn) != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("depends_on requires replace_depends_on"))
	}
	if !m.GetReplaceSpecRefs() && len(m.SpecRefs) != 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("spec_refs requires replace_spec_refs"))
	}
	dependsOn := cleanTaskStrings(m.DependsOn)
	for _, dep := range dependsOn {
		if dep == m.Id {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("task must not depend on itself"))
		}
	}
	specRefs := cleanTaskStrings(m.SpecRefs)
	assignee, err := docs.ParseAssignee(m.GetAssignee())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	t, err := store.UpdateChecked(m.Id, func(t *docs.Task) error {
		if m.Status != nil && docs.Status(m.GetStatus()) == docs.StatusDone && t.Status != docs.StatusDone {
			owner := t.IsOwnerTask()
			if m.Assignee != nil {
				owner = assignee == docs.AssigneeOwner
			}
			if owner {
				return docs.ErrOwnerCompletionNeedsNote
			}
		}
		if m.Status != nil {
			t.Status = docs.Status(m.GetStatus())
		}
		if m.Priority != nil {
			t.Priority = int(m.GetPriority())
		}
		if m.Title != nil {
			t.Title = strings.TrimSpace(m.GetTitle())
		}
		if m.Body != nil {
			t.Body = m.GetBody()
		}
		if m.GetReplaceDependsOn() {
			t.DependsOn = dependsOn
		}
		if m.GetReplaceSpecRefs() {
			t.SpecRefs = specRefs
		}
		if m.Assignee != nil {
			t.Assignee = assignee
		}
		return nil
	})
	if errors.Is(err, docs.ErrOwnerCompletionNeedsNote) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	tasks, listErr := store.ListMetadata()
	if listErr != nil {
		return nil, connect.NewError(connect.CodeInternal, listErr)
	}
	return connect.NewResponse(&v1.UpdateTaskResponse{Task: s.taskDetail(req.Msg.Project, t, tasks)}), nil
}

// cleanTaskStrings normalizes editable string-list fields while preserving the
// order entered by the user. Empty and duplicate values are omitted.
func cleanTaskStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// CreateTask adds a new task to the backlog. It composes the same
// canonical scaffold as the capture agent (docs.TaskBody) and assigns the next
// id via the docs Store (serialized by its directory lock; like UpdateTask it
// does not wait on the worktree execution lease). Used by
// `ycc task add` when a daemon is available.
func (s *Server) CreateTask(_ context.Context, req *connect.Request[v1.CreateTaskRequest]) (*connect.Response[v1.CreateTaskResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	m := req.Msg
	if strings.TrimSpace(m.Title) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("title must not be blank"))
	}
	prio := int(m.Priority)
	if prio == 0 {
		prio = 3
	} else if prio < 1 || prio > 5 {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("priority %d out of range (1..5)", prio))
	}
	assignee, err := docs.ParseAssignee(m.Assignee)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	t, err := store.CreateFrom(docs.Task{Title: strings.TrimSpace(m.Title), Body: docs.TaskBody(m.Body), Priority: prio,
		DependsOn: m.DependsOn, SpecRefs: m.SpecRefs, Assignee: assignee})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	if t.IsOwnerTask() {
		s.mgr.NotifyOwnerTask(m.Project, "", t.ID, t.Title)
	}
	tasks, listErr := store.ListMetadata()
	if listErr != nil {
		return nil, connect.NewError(connect.CodeInternal, listErr)
	}
	return connect.NewResponse(&v1.CreateTaskResponse{Task: s.taskDetail(m.Project, t, tasks)}), nil
}

// ListOwnerTasks lists the open owner tasks of every registered project, each
// with the open tasks it unblocks, ordered by that count (spec §6.2). A project
// whose backlog cannot be read is reported in errors rather than failing the list.
func (s *Server) ListOwnerTasks(_ context.Context, _ *connect.Request[v1.ListOwnerTasksRequest]) (*connect.Response[v1.ListOwnerTasksResponse], error) {
	resp := &v1.ListOwnerTasksResponse{}
	for _, p := range s.mgr.Projects() {
		store, err := s.mgr.Backlog(p.Name)
		var tasks []*docs.Task
		if err == nil {
			tasks, err = store.ListMetadata()
		}
		if err != nil {
			resp.Errors = append(resp.Errors, p.Name+": "+err.Error())
			continue
		}
		for _, item := range docs.OwnerQueue(tasks) {
			t := item.Task
			summary := ""
			if full, err := store.Get(t.ID); err == nil {
				summary = docs.OwnerSummary(full.Body)
			}
			out := &v1.OwnerTask{Project: p.Name, Id: t.ID, Title: t.Title, Status: string(t.Status),
				Priority: int32(t.Priority), Updated: t.Updated, Summary: summary}
			for _, d := range item.Unblocks {
				out.Unblocks = append(out.Unblocks, &v1.OwnerTaskDependent{Id: d.ID, Title: d.Title, Status: string(d.Status)})
			}
			resp.Tasks = append(resp.Tasks, out)
		}
	}
	sort.SliceStable(resp.Tasks, func(i, j int) bool {
		a, b := resp.Tasks[i], resp.Tasks[j]
		if len(a.Unblocks) != len(b.Unblocks) {
			return len(a.Unblocks) > len(b.Unblocks)
		}
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		return a.Id < b.Id
	})
	return connect.NewResponse(resp), nil
}

// CompleteOwnerTask marks an open owner task done with the user's outcome note.
// Like UpdateTask it takes only the docs Store lock.
func (s *Server) CompleteOwnerTask(_ context.Context, req *connect.Request[v1.CompleteOwnerTaskRequest]) (*connect.Response[v1.CompleteOwnerTaskResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if strings.TrimSpace(req.Msg.Note) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("an outcome note is required"))
	}
	if _, err := store.Get(req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	t, err := store.CompleteOwner(req.Msg.Id, req.Msg.Note)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	tasks, err := store.ListMetadata()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.CompleteOwnerTaskResponse{Task: s.taskDetail(req.Msg.Project, t, tasks)}), nil
}

// GetProjectDigest reports what changed in a project since the user last looked.
func (s *Server) GetProjectDigest(_ context.Context, req *connect.Request[v1.GetProjectDigestRequest]) (*connect.Response[v1.GetProjectDigestResponse], error) {
	var since time.Time
	if req.Msg.Since != "" {
		t, err := time.Parse(time.RFC3339Nano, req.Msg.Since)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("since: %w", err))
		}
		since = t
	}
	d, err := s.mgr.ProjectDigest(req.Msg.Project, since)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	rows := func(tasks []session.DigestTask) []*v1.ProjectDigestTask {
		out := make([]*v1.ProjectDigestTask, 0, len(tasks))
		for _, t := range tasks {
			out = append(out, &v1.ProjectDigestTask{Id: t.ID, Title: t.Title, Status: t.Status,
				ChangedAt: rfc3339(t.ChangedAt.UTC()), Owner: t.Owner})
		}
		return out
	}
	resp := &v1.GetProjectDigestResponse{
		Since:       rfc3339(d.Since.UTC()),
		AsOf:        rfc3339(d.AsOf.UTC()),
		SeenThrough: rfc3339(d.SeenThrough.UTC()),
		Changed:     d.Changed,
		Completed:   rows(d.Completed),
		Blocked:     rows(d.Blocked),
		InReview:    rows(d.InReview),
		OwnerTasks:  rows(d.OwnerTasks),
	}
	if l := d.Loop; l != nil {
		resp.Loop = &v1.ProjectDigestLoop{State: l.State, Outcome: l.Outcome,
			StartedAt: rfc3339(l.StartedAt.UTC()), FinishedAt: rfc3339(l.FinishedAt.UTC()),
			SessionsRun: int32(l.SessionsRun), Completed: int32(l.Completed), Blocked: int32(l.Blocked), InReview: int32(l.InReview)}
	}
	return connect.NewResponse(resp), nil
}

// MarkProjectDigestSeen advances a project's shared digest seen mark.
func (s *Server) MarkProjectDigestSeen(_ context.Context, req *connect.Request[v1.MarkProjectDigestSeenRequest]) (*connect.Response[v1.MarkProjectDigestSeenResponse], error) {
	t, err := time.Parse(time.RFC3339Nano, req.Msg.SeenThrough)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("seen_through: %w", err))
	}
	got, err := s.mgr.MarkProjectDigestSeen(req.Msg.Project, t)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.MarkProjectDigestSeenResponse{SeenThrough: rfc3339(got.UTC())}), nil
}

// DeleteTask removes a backlog task. Like UpdateTask it takes only the docs
// Store lock, not the worktree execution lease.
func (s *Server) DeleteTask(_ context.Context, req *connect.Request[v1.DeleteTaskRequest]) (*connect.Response[v1.DeleteTaskResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if strings.TrimSpace(req.Msg.Id) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("id required"))
	}
	if _, err := store.Get(req.Msg.Id); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	edited, err := store.Delete(req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.DeleteTaskResponse{UpdatedDependents: edited}), nil
}

// ListPlans returns the in-repo plan library (plans/*.md) so clients can browse
// saved runbooks. Read-only.
func (s *Server) ListPlans(_ context.Context, req *connect.Request[v1.ListPlansRequest]) (*connect.Response[v1.ListPlansResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	plans, err := store.ListPlans()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var out []*v1.PlanSummary
	for _, p := range plans {
		out = append(out, &v1.PlanSummary{Name: p.Name, Title: p.Title, Path: p.Path})
	}
	return connect.NewResponse(&v1.ListPlansResponse{Plans: out}), nil
}

// GetPlan returns one saved plan's markdown content for viewing.
func (s *Server) GetPlan(_ context.Context, req *connect.Request[v1.GetPlanRequest]) (*connect.Response[v1.GetPlanResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	content, err := store.ReadPlan(req.Msg.Name)
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err)
	}
	// Derive title from the listing (first heading) when available, else the name.
	title := req.Msg.Name
	if plans, lerr := store.ListPlans(); lerr == nil {
		for _, p := range plans {
			if p.Name == req.Msg.Name || p.Name == strings.TrimSuffix(req.Msg.Name, ".md") {
				title = p.Title
				break
			}
		}
	}
	return connect.NewResponse(&v1.GetPlanResponse{Name: req.Msg.Name, Title: title, Content: content}), nil
}

// GetMemory returns the project's memory.md — the agents' advisory operational
// notes — so clients can view what the agents have learned about
// working on the project. Read-only; a missing file is not an error (empty
// content), matching docs.Store.ReadMemory.
func (s *Server) GetMemory(_ context.Context, req *connect.Request[v1.GetMemoryRequest]) (*connect.Response[v1.GetMemoryResponse], error) {
	store, err := s.mgr.Backlog(req.Msg.Project)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	content, err := store.ReadMemory()
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	status := docs.MemoryStatusOf(content)
	resp := &v1.GetMemoryResponse{
		Content: content, Path: store.MemoryPath(),
		ActiveBytes: int32(status.ActiveBytes), ActiveNotes: int32(status.ActiveNotes),
		SoftBudget: int32(status.SoftBudget), HardBudget: int32(status.HardBudget),
	}
	if info, err := s.mgr.MemoryGroomInfo(req.Msg.Project); err == nil {
		resp.AutoGroom = info.Enabled
		resp.GroomSessionId = info.RunningSession
		if last := info.Last; last.LastSession != "" {
			run := &v1.MemoryGroomRun{
				SessionId: last.LastSession, StartedUnix: last.LastStarted.Unix(),
				ActiveBefore: int32(last.ActiveBefore), ActiveAfter: int32(last.ActiveAfter), Outcome: last.Outcome,
			}
			if !last.LastFinished.IsZero() {
				run.FinishedUnix = last.LastFinished.Unix()
			}
			resp.LastGroom = run
		}
	}
	return connect.NewResponse(resp), nil
}

// CaptureBacklogItem runs the lightweight, off-stream quick-add capture agent to
// turn a natural-language description into a backlog task without disturbing any
// running session. It streams the capture agent's action
// log live (the same Event stream as Subscribe), ending with a terminal
// `capture_result` event whose data carries {task_id,title,question} on success
// (or {error} on failure / a clarifying question via `question`).
func (s *Server) CaptureBacklogItem(ctx context.Context, req *connect.Request[v1.CaptureBacklogItemRequest], stream *connect.ServerStream[v1.Event]) error {
	if strings.TrimSpace(req.Msg.Description) == "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("description is required"))
	}
	ch := make(chan event.Event, 64)
	go func() {
		res, err := s.mgr.CaptureBacklogItem(ctx, req.Msg.Project, req.Msg.Description, req.Msg.PriorQuestion, req.Msg.PriorAnswer, func(ev event.Event) {
			select {
			case ch <- ev:
			case <-ctx.Done():
			}
		})
		// Terminal event: the stream has already started, so a mid-stream gRPC
		// error code is no longer possible — surface failures (including an
		// unknown project) via the capture_result error field instead.
		data := map[string]any{}
		if err != nil {
			data["error"] = err.Error()
		} else {
			data["task_id"] = res.TaskID
			data["title"] = res.Title
			data["question"] = res.Question
		}
		select {
		case ch <- event.Event{Actor: "capture", Type: "capture_result", Data: data}:
		case <-ctx.Done():
		}
		close(ch)
	}()
	for ev := range ch {
		if err := stream.Send(toProto(ev)); err != nil {
			return err
		}
	}
	return nil
}

// GetUsage returns the aggregated, priced usage/cost breakdown for a project's
// workspace so non-CLI clients can render it.
func (s *Server) GetUsage(_ context.Context, req *connect.Request[v1.GetUsageRequest]) (*connect.Response[v1.GetUsageResponse], error) {
	var groupBy []usage.Dim
	for _, g := range req.Msg.GroupBy {
		d, err := usage.ParseDim(g)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		groupBy = append(groupBy, d)
	}
	opts := usage.Options{GroupBy: groupBy, Task: strings.TrimSpace(req.Msg.Task)}
	if req.Msg.Since != "" {
		t, err := time.Parse("2006-01-02", req.Msg.Since)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		opts.Since = t
	}
	if req.Msg.Until != "" {
		t, err := time.Parse("2006-01-02", req.Msg.Until)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		opts.Until = t
	}
	res, err := s.mgr.UsageReport(req.Msg.Project, opts)
	if err != nil {
		// An unknown project is client input; a scan/IO failure is internal.
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := &v1.GetUsageResponse{Workspace: res.Workspace, Total: usageRowToProto(res.Total)}
	for _, r := range res.Rows {
		out.Rows = append(out.Rows, usageRowToProto(r))
	}
	return connect.NewResponse(out), nil
}

// GetUsageHours returns hourly agent activity (tokens, model turns, busy time)
// for the usage page's week heatmap, scoped like GetUsage.
func (s *Server) GetUsageHours(_ context.Context, req *connect.Request[v1.GetUsageHoursRequest]) (*connect.Response[v1.GetUsageHoursResponse], error) {
	opts := usage.Options{Task: strings.TrimSpace(req.Msg.Task)}
	for _, d := range []struct {
		wire string
		dst  *time.Time
	}{{req.Msg.Since, &opts.Since}, {req.Msg.Until, &opts.Until}} {
		if d.wire == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", d.wire)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		*d.dst = t
	}
	hours, ws, err := s.mgr.UsageHours(req.Msg.Project, opts)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	out := &v1.GetUsageHoursResponse{Workspace: ws}
	for _, h := range hours {
		out.Hours = append(out.Hours, &v1.UsageHour{
			StartUnix: h.Hour.Unix(), Tokens: int64(h.Tokens), Turns: int64(h.Turns), BusySeconds: int64(h.BusySeconds),
		})
	}
	return connect.NewResponse(out), nil
}

// GetSubscriptionUsage returns cached, best-effort provider-side allowance for
// every subscription account of the providers with OAuth models, fetched
// concurrently. Provider failures are represented as account state, not RPC
// failures, so awareness telemetry cannot disrupt the rest of the UI.
func (s *Server) GetSubscriptionUsage(ctx context.Context, req *connect.Request[v1.GetSubscriptionUsageRequest]) (*connect.Response[v1.GetSubscriptionUsageResponse], error) {
	targets, cfgs := s.subscriptionUsageTargets()
	accounts := s.subUsage.GetAccounts(ctx, targets, req.Msg.Refresh)
	out := &v1.GetSubscriptionUsageResponse{}
	for i, account := range accounts {
		out.Accounts = append(out.Accounts, s.subscriptionUsageAccount(account, cfgs[i]))
	}
	return connect.NewResponse(out), nil
}

// GetBudget returns the configured spend-guard caps so
// the TUI work-loop driver can enforce the per-loop-run cap client-side. Session
// caps are enforced daemon-side; this only exposes the configured values.
func (s *Server) GetBudget(_ context.Context, _ *connect.Request[v1.GetBudgetRequest]) (*connect.Response[v1.GetBudgetResponse], error) {
	b := s.mgr.Budget()
	return connect.NewResponse(&v1.GetBudgetResponse{
		SessionCost:   b.SessionCost,
		SessionTokens: b.SessionTokens,
		LoopCost:      b.LoopCost,
		LoopTokens:    b.LoopTokens,
	}), nil
}

// Notify routes a client-originated notification (the work-loop digest) through
// the daemon-side webhook notifier. It validates the kind against the
// known set and returns delivered=false when the daemon has no notifier configured
// or the kind is muted.
func (s *Server) Notify(_ context.Context, req *connect.Request[v1.NotifyRequest]) (*connect.Response[v1.NotifyResponse], error) {
	kind := req.Msg.Kind
	if !config.NotifyEventKinds[kind] {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unknown notify kind %q", kind))
	}
	delivered := s.mgr.Notify(kind, req.Msg.Project, req.Msg.SessionId, req.Msg.Line)
	return connect.NewResponse(&v1.NotifyResponse{Delivered: delivered}), nil
}

// StartWorkLoop starts a daemon-side unattended work loop for a project. The
// loop survives client disconnects; the returned snapshot
// carries the current session id for Subscribe. An unknown project is client
// input (InvalidArgument), as is a parallel outside 0..16; an already-running
// loop is FailedPrecondition.
func (s *Server) StartWorkLoop(_ context.Context, req *connect.Request[v1.StartWorkLoopRequest]) (*connect.Response[v1.StartWorkLoopResponse], error) {
	if p := req.Msg.Parallel; p < 0 || p > docs.MaxWorkLoopParallel {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("parallel must be between 0 and %d", docs.MaxWorkLoopParallel))
	}
	wl, err := s.mgr.StartWorkLoopWith(req.Msg.Project, session.WorkLoopOptions{Parallel: int(req.Msg.Parallel)})
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrLoopRunning):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.StartWorkLoopResponse{Loop: s.workLoopProto(wl)}), nil
}

// ResizeWorkLoop changes the live target without interrupting working sessions.
func (s *Server) ResizeWorkLoop(_ context.Context, req *connect.Request[v1.ResizeWorkLoopRequest]) (*connect.Response[v1.ResizeWorkLoopResponse], error) {
	wl, err := s.mgr.ResizeWorkLoop(req.Msg.Project, req.Msg.LoopId, int(req.Msg.Parallel))
	if err != nil {
		switch {
		case errors.Is(err, session.ErrUnknownProject), errors.Is(err, session.ErrInvalidLoopParallel):
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		case errors.Is(err, session.ErrLoopNotLive), errors.Is(err, session.ErrLoopStopping):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err)
		default:
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return connect.NewResponse(&v1.ResizeWorkLoopResponse{Loop: s.workLoopProto(wl)}), nil
}

// StopWorkLoop gracefully stops a running loop (working sessions finish, no
// next session is picked). A missing loop is not an error — it returns an empty
// response (nil loop).
func (s *Server) StopWorkLoop(_ context.Context, req *connect.Request[v1.StopWorkLoopRequest]) (*connect.Response[v1.StopWorkLoopResponse], error) {
	wl, err := s.mgr.StopWorkLoop(req.Msg.Project)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.StopWorkLoopResponse{Loop: s.workLoopProto(wl)}), nil
}

// GetWorkLoop returns the current loop snapshot so a reconnecting client can
// observe state and Subscribe to the current session. No active loop returns an
// empty response (nil loop), not an error.
func (s *Server) GetWorkLoop(_ context.Context, req *connect.Request[v1.GetWorkLoopRequest]) (*connect.Response[v1.GetWorkLoopResponse], error) {
	wl, err := s.mgr.GetWorkLoop(req.Msg.Project)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.GetWorkLoopResponse{Loop: s.workLoopProto(wl)}), nil
}

// GetWorkLoopPreflight reports in_review tasks whose work is uncommitted in the
// project's workspace, for a warning before StartWorkLoop.
func (s *Server) GetWorkLoopPreflight(_ context.Context, req *connect.Request[v1.GetWorkLoopPreflightRequest]) (*connect.Response[v1.GetWorkLoopPreflightResponse], error) {
	pre, err := s.mgr.WorkLoopPreflight(req.Msg.Project)
	if err != nil {
		if errors.Is(err, session.ErrUnknownProject) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.GetWorkLoopPreflightResponse{
		UncommittedInReview: digestTasksToProto(pre.InReview),
		UncommittedPaths:    int32(pre.Paths),
		ConfiguredParallel:  int32(pre.Parallel),
	}), nil
}

// workLoopProto marshals a work-loop snapshot for loop views, its slots
// annotated with task titles, intents and latest activity.
func (s *Server) workLoopProto(wl *session.WorkLoop) *v1.WorkLoopInfo {
	s.mgr.AnnotateWorkLoopSlots(wl)
	return workLoopToProto(wl)
}

// workLoopToProto marshals a work-loop snapshot to its proto form (nil-safe → nil).
func workLoopToProto(wl *session.WorkLoop) *v1.WorkLoopInfo {
	if wl == nil {
		return nil
	}
	startedAt := ""
	if !wl.StartedAt.IsZero() {
		startedAt = wl.StartedAt.UTC().Format(time.RFC3339)
	}
	resumeAt := ""
	if !wl.ResumeAt.IsZero() {
		resumeAt = wl.ResumeAt.UTC().Format(time.RFC3339)
	}
	finishedAt := ""
	if !wl.FinishedAt.IsZero() {
		finishedAt = wl.FinishedAt.UTC().Format(time.RFC3339)
	}
	info := &v1.WorkLoopInfo{
		LoopId:                   wl.LoopID,
		Project:                  wl.Project,
		State:                    wl.State,
		CurrentSessionId:         wl.CurrentSessionID,
		Outcome:                  wl.Outcome,
		StartedAt:                startedAt,
		FinishedAt:               finishedAt,
		ResumeAt:                 resumeAt,
		WaitKind:                 wl.WaitKind,
		SessionsRun:              int32(wl.SessionsRun),
		TotalTokens:              wl.TotalTokens,
		TotalCost:                wl.TotalCost,
		CostStatus:               wl.CostStatus,
		SessionTokenLimit:        wl.SessionTokenLimit,
		SessionCostLimit:         wl.SessionCostLimit,
		SessionTimeLimitSecs:     wl.SessionTimeLimitSecs,
		LoopTokenLimit:           wl.LoopTokenLimit,
		LoopCostLimit:            wl.LoopCostLimit,
		LoopTimeLimitSecs:        wl.LoopTimeLimitSecs,
		CostLimitsPricedOnly:     wl.CostLimitsPricedOnly,
		ResourceEnvelopeCaptured: wl.ResourceEnvelopeCaptured,
	}
	for _, sn := range wl.Sessions {
		info.Sessions = append(info.Sessions, &v1.WorkLoopSession{
			SessionId: sn.SessionID, Focus: sn.Focus, Attempt: int32(sn.Attempt),
			Evidence: sn.Evidence, ErrorKind: sn.ErrorKind, ErrorMessage: sn.ErrorMessage,
			ErrorRetryable: sn.ErrorRetryable, Tokens: sn.Tokens, Cost: sn.Cost,
			PriceStatus: sn.PriceStatus, DurationSecs: sn.DurationSecs,
			CreatedTasks: sn.CreatedTasks,
		})
	}
	info.Completed = digestTasksToProto(wl.Completed)
	info.Blocked = digestTasksToProto(wl.Blocked)
	info.InReview = digestTasksToProto(wl.InReview)
	info.Created = digestTasksToProto(wl.Created)
	info.Unfinished = digestTasksToProto(wl.Unfinished)
	info.UncommittedInReview = digestTasksToProto(wl.UncommittedInReview)
	info.UncommittedPaths = int32(wl.UncommittedPaths)
	info.Parallel = int32(wl.Parallel)
	for _, slot := range wl.Slots {
		since := ""
		if !slot.Since.IsZero() {
			since = slot.Since.UTC().Format(time.RFC3339)
		}
		info.Slots = append(info.Slots, &v1.WorkLoopSlot{
			Slot: int32(slot.Slot), SessionId: slot.SessionID, TaskId: slot.Task, State: slot.State, Since: since,
			TaskTitle: slot.TaskTitle, Intent: slot.Intent, LastActivity: rfc3339OrEmpty(slot.LastActivity),
			Detached: slot.Detached,
		})
	}
	for _, l := range wl.ManualLandings {
		info.ManualLandings = append(info.ManualLandings, &v1.WorkLoopLanding{Sha: l.SHA, Subject: l.Subject})
	}
	return info
}

func digestTasksToProto(tasks []session.WorkLoopDigestTask) []*v1.WorkLoopDigestTask {
	if len(tasks) == 0 {
		return nil
	}
	out := make([]*v1.WorkLoopDigestTask, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, &v1.WorkLoopDigestTask{
			Id: t.ID, Title: t.Title, Status: t.Status, Sha: t.SHA,
			VerdictTally: t.VerdictTally, Tokens: t.Tokens, Cost: t.Cost,
			PriceStatus: t.PriceStatus, Reason: t.Reason, Attempts: int32(t.Attempts),
			LatestEvidence: t.LatestEvidence, RemainingCriteria: t.RemainingCriteria,
			NextStep: t.NextStep,
		})
	}
	return out
}

func usageRowToProto(r usage.Row) *v1.UsageRow {
	return &v1.UsageRow{
		Task:        r.Task,
		Model:       r.Model,
		Session:     r.Session,
		Agent:       r.Agent,
		Day:         r.Day,
		Input:       int64(r.Tokens.Input),
		Output:      int64(r.Tokens.Output),
		CacheRead:   int64(r.Tokens.CacheRead),
		CacheWrite:  int64(r.Tokens.CacheWrite),
		Total:       int64(r.Tokens.Total),
		Cost:        r.Cost,
		PriceStatus: string(r.Status),
	}
}

// transcriptEventToProto only filters wire presentation data. Snapshot events
// share their maps with the live log, whose provider state must remain intact for
// model replay; never delete from the original map or alter other event families.
func transcriptEventToProto(ev event.Event, omitProviderState bool) *v1.Event {
	if omitProviderState && ev.Type == event.ModelTurn {
		if _, ok := ev.Data["thinking_blocks"]; ok {
			ev.Data = maps.Clone(ev.Data)
			delete(ev.Data, "thinking_blocks")
		}
	}
	return toProto(ev)
}

func toProto(ev event.Event) *v1.Event {
	var dataJSON string
	if len(ev.Data) > 0 {
		if b, err := json.Marshal(ev.Data); err == nil {
			dataJSON = string(b)
		}
	}
	return &v1.Event{
		Seq:       int64(ev.Seq),
		Ts:        ev.TS.Format("2006-01-02T15:04:05.000Z07:00"),
		Actor:     ev.Actor,
		Type:      string(ev.Type),
		DataJson:  dataJSON,
		Transient: ev.Transient,
	}
}
