package server

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/whyrusleeping/ycc/internal/upload"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

// BeginUpload starts a chunked upload into the project's upload directory.
func (s *Server) BeginUpload(_ context.Context, req *connect.Request[v1.BeginUploadRequest]) (*connect.Response[v1.BeginUploadResponse], error) {
	root, err := s.uploadRoot(req.Msg.Project)
	if err != nil {
		return nil, err
	}
	id, err := s.uploads.Begin(root, req.Msg.FileName, req.Msg.Size, req.Msg.Sha256)
	if err != nil {
		return nil, uploadError(err)
	}
	return connect.NewResponse(&v1.BeginUploadResponse{UploadId: id, MaxChunkBytes: upload.MaxChunkBytes}), nil
}

// UploadChunk stores one chunk of an upload.
func (s *Server) UploadChunk(_ context.Context, req *connect.Request[v1.UploadChunkRequest]) (*connect.Response[v1.UploadChunkResponse], error) {
	root, err := s.uploadRoot(req.Msg.Project)
	if err != nil {
		return nil, err
	}
	received, err := s.uploads.Write(root, req.Msg.UploadId, req.Msg.Offset, req.Msg.Data)
	if err != nil {
		return nil, uploadError(err)
	}
	return connect.NewResponse(&v1.UploadChunkResponse{Received: received}), nil
}

// GetUpload reports how much of an upload has arrived, for resuming.
func (s *Server) GetUpload(_ context.Context, req *connect.Request[v1.GetUploadRequest]) (*connect.Response[v1.GetUploadResponse], error) {
	root, err := s.uploadRoot(req.Msg.Project)
	if err != nil {
		return nil, err
	}
	st, err := s.uploads.Status(root, req.Msg.UploadId)
	if err != nil {
		return nil, uploadError(err)
	}
	return connect.NewResponse(&v1.GetUploadResponse{FileName: st.Name, Size: st.Size, Received: st.Received}), nil
}

// FinishUpload verifies a complete upload and places it in the upload directory.
func (s *Server) FinishUpload(ctx context.Context, req *connect.Request[v1.FinishUploadRequest]) (*connect.Response[v1.FinishUploadResponse], error) {
	root, err := s.uploadRoot(req.Msg.Project)
	if err != nil {
		return nil, err
	}
	res, err := s.uploads.Finish(ctx, root, req.Msg.UploadId)
	if err != nil {
		return nil, uploadError(err)
	}
	return connect.NewResponse(&v1.FinishUploadResponse{Path: res.Path, Size: res.Size, Sha256: res.SHA256}), nil
}

// CancelUpload discards an in-progress upload.
func (s *Server) CancelUpload(_ context.Context, req *connect.Request[v1.CancelUploadRequest]) (*connect.Response[v1.CancelUploadResponse], error) {
	root, err := s.uploadRoot(req.Msg.Project)
	if err != nil {
		return nil, err
	}
	if err := s.uploads.Cancel(root, req.Msg.UploadId); err != nil {
		return nil, uploadError(err)
	}
	return connect.NewResponse(&v1.CancelUploadResponse{}), nil
}

// uploadRoot is the project's primary checkout; uploads never target a
// session worktree.
func (s *Server) uploadRoot(project string) (string, error) {
	root, _, err := s.mgr.FileRoot(project, "")
	if err != nil {
		return "", fileError(err)
	}
	return root, nil
}

func uploadError(err error) error {
	switch {
	case errors.Is(err, upload.ErrInvalid), errors.Is(err, upload.ErrTooLarge):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, upload.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, upload.ErrNoSpace):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, upload.ErrOffset), errors.Is(err, upload.ErrIncomplete):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, upload.ErrChecksum):
		return connect.NewError(connect.CodeDataLoss, err)
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, err)
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}
