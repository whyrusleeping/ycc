package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect"

	"github.com/whyrusleeping/ycc/internal/notify"
	v1 "github.com/whyrusleeping/ycc/proto/ycc/v1"
)

var errNoPushDevices = errors.New("push device registry unavailable (see the daemon log)")

func pushDeviceProto(d notify.Device) *v1.PushDevice {
	return &v1.PushDevice{
		Id:           d.ID,
		Name:         d.Name,
		Environment:  d.Environment,
		Server:       d.Server,
		RegisteredAt: d.RegisteredAt.UTC().Format(time.RFC3339),
	}
}

// RegisterPushDevice records an iOS app install's APNs device token.
func (s *Server) RegisterPushDevice(_ context.Context, req *connect.Request[v1.RegisterPushDeviceRequest]) (*connect.Response[v1.RegisterPushDeviceResponse], error) {
	devices := s.mgr.PushDevices()
	if devices == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errNoPushDevices)
	}
	m := req.Msg
	dev, err := devices.Register(notify.Device{
		ID:          m.Id,
		Token:       m.Token,
		Environment: m.Environment,
		Name:        m.Name,
		Server:      m.Server,
	}, time.Now())
	if err != nil {
		if errors.Is(err, notify.ErrInvalidDevice) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.RegisterPushDeviceResponse{
		Device:         pushDeviceProto(dev),
		ApnsConfigured: s.mgr.APNsEnabled(),
	}), nil
}

// ListPushDevices lists the registered devices without their tokens.
func (s *Server) ListPushDevices(_ context.Context, _ *connect.Request[v1.ListPushDevicesRequest]) (*connect.Response[v1.ListPushDevicesResponse], error) {
	resp := &v1.ListPushDevicesResponse{ApnsConfigured: s.mgr.APNsEnabled()}
	for _, d := range s.mgr.PushDevices().List() {
		resp.Devices = append(resp.Devices, pushDeviceProto(d))
	}
	return connect.NewResponse(resp), nil
}

// RemovePushDevice unregisters a device; removing an unknown id is not an error.
func (s *Server) RemovePushDevice(_ context.Context, req *connect.Request[v1.RemovePushDeviceRequest]) (*connect.Response[v1.RemovePushDeviceResponse], error) {
	removed, err := s.mgr.PushDevices().Remove(req.Msg.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return connect.NewResponse(&v1.RemovePushDeviceResponse{Removed: removed}), nil
}
